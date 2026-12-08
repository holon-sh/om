import * as discover from "./discover.js";
import {
  MCPStream,
  OMError,
  Runtime,
  createRuntime,
  decodeBase64,
  defaultRuntime,
  encodeBase64,
  fetchStreamTransport,
  fetchTransport,
  headersFromFetch,
  normalizeHeaders,
  toBytes,
} from "./runtime.js";

const EMPTY_BYTES = new Uint8Array(0);
const DISPOSE = Symbol.dispose ?? Symbol.for("Symbol.dispose");

const documentFinalizer =
  typeof FinalizationRegistry === "function"
    ? new FinalizationRegistry(({ runtime, handle }) => {
        try {
          runtime._closeDocument(handle);
        } catch {
          // Ignore cleanup errors during GC.
        }
      })
    : null;

/**
 * @param {any} raw
 */
function parseInput(raw) {
  /** @type {{ name: string; default?: string; choices?: readonly string[]; authorization?: { readonly issuer: string; readonly scopes: readonly string[] } }} */
  const input = { name: String(raw.name) };
  if (raw.default !== undefined && raw.default !== null) {
    input.default = String(raw.default);
  }
  if (Array.isArray(raw.choices)) {
    input.choices = Object.freeze(raw.choices.map(String));
  }
  if (raw.authorization != null) {
    input.authorization = Object.freeze({
      issuer: String(raw.authorization.issuer),
      scopes: Object.freeze(
        Array.isArray(raw.authorization.scopes) ? raw.authorization.scopes.map(String) : [],
      ),
    });
  }
  return Object.freeze(input);
}

/**
 * @param {any} credential
 */
function serializeCredential(credential) {
  if (credential == null) {
    return undefined;
  }
  if (credential.kind === "bearer") {
    return { kind: "bearer" };
  }
  if (credential.kind === "apiKeyHeader" && typeof credential.name === "string") {
    return { kind: "apiKeyHeader", name: credential.name };
  }
  throw new OMError(`unknown credential kind ${JSON.stringify(credential?.kind)}`);
}

/**
 * @param {readonly string[]} names
 * @param {Record<string, string | undefined> | undefined} inputs
 * @returns {Record<string, string>}
 */
function pickInputs(names, inputs) {
  if (!inputs) {
    return {};
  }
  /** @type {Record<string, string>} */
  const out = {};
  for (const name of names) {
    const value = inputs[name];
    if (value !== undefined) {
      out[name] = String(value);
    }
  }
  return out;
}

/**
 * @param {Record<string, string | undefined> | undefined} inputs
 * @returns {Record<string, string>}
 */
function pickOMInputs(inputs) {
  if (!inputs) {
    return {};
  }
  /** @type {Record<string, string>} */
  const out = {};
  for (const [key, value] of Object.entries(inputs)) {
    if (key.startsWith("OM_") && value !== undefined) {
      out[key] = String(value);
    }
  }
  return out;
}

/**
 * @param {any} request
 */
async function normalizeMCPRequest(request) {
  if (typeof Request !== "undefined" && request instanceof Request) {
    const parsedUrl = new URL(request.url);
    const body = request.body !== null ? new Uint8Array(await request.arrayBuffer()) : undefined;
    return {
      method: request.method,
      path: `${parsedUrl.pathname}${parsedUrl.search}`,
      headers: headersFromFetch(request.headers),
      body,
    };
  }
  return {
    method: request?.method ?? "POST",
    path: request?.path ?? "/mcp",
    headers: normalizeHeaders(request?.headers),
    body: request?.body !== undefined ? toBytes(request.body) : undefined,
  };
}

/**
 * An immutable compiled API model held in-process in the om WASM runtime.
 */
export class Document {
  /** @type {Runtime} */
  #runtime;
  /** @type {number | null} */
  #handle;
  /** @type {boolean} */
  #closed = false;
  /** @type {readonly string[]} */
  #inputNames;

  /**
   * @param {Runtime} runtime
   * @param {number} handle
   * @param {{ title: string; version: string; description: string; server: string; inputs: readonly any[] }} meta
   */
  constructor(runtime, handle, meta) {
    this.#runtime = runtime;
    this.#handle = handle;
    this.title = meta.title;
    this.version = meta.version;
    this.description = meta.description;
    this.server = meta.server;
    this.inputs = Object.freeze(meta.inputs);
    this.#inputNames = this.inputs.map((i) => i.name);
    documentFinalizer?.register(this, { runtime, handle }, this);
  }

  /**
   * @internal
   * @param {Runtime} runtime
   * @param {any} meta
   * @returns {Document}
   */
  static _fromMeta(runtime, meta) {
    const rawInputs = Array.isArray(meta.inputs) ? meta.inputs : [];
    return new Document(runtime, Number(meta.document), {
      title: meta.title ?? "",
      version: meta.version ?? "",
      description: meta.description ?? "",
      server: meta.server ?? "",
      inputs: rawInputs.map(parseInput),
    });
  }

  /**
   * Loads a serialized Document JSON model, optionally overriding its server URL.
   *
   * @param {Uint8Array | string | Record<string, unknown>} model
   * @param {{ server?: string; runtime?: Runtime }} [options]
   * @returns {Promise<Document>}
   */
  static async fromJSON(model, options = {}) {
    const rt = options.runtime ?? (await defaultRuntime());
    /** @type {Record<string, unknown>} */
    const payload = {
      op: "load_document",
      model:
        typeof model === "string" || model instanceof Uint8Array ? encodeBase64(model) : model,
    };
    if (options.server !== undefined) {
      payload.server = options.server;
    }
    return Document._fromMeta(rt, rt.callSync(payload));
  }

  /**
   * @returns {number}
   */
  #requireHandle() {
    if (this.#closed || this.#handle === null) {
      throw new OMError("document is closed");
    }
    return this.#handle;
  }

  /**
   * Releases the document handle in the WASM runtime. Idempotent.
   */
  close() {
    if (this.#closed) {
      return;
    }
    this.#closed = true;
    const handle = this.#handle;
    this.#handle = null;
    documentFinalizer?.unregister(this);
    if (handle !== null) {
      this.#runtime._closeDocument(handle);
    }
  }

  [DISPOSE]() {
    this.close();
  }

  /**
   * Serializes the compiled Document to its portable JSON model bytes.
   *
   * @returns {Uint8Array}
   */
  toJSON() {
    const res = this.#runtime.callSync({
      op: "document_json",
      document: this.#requireHandle(),
    });
    return decodeBase64(res.model);
  }

  /**
   * Lists a page of MCP tools defined by this Document.
   *
   * @param {string} [cursor]
   */
  tools(cursor = "") {
    /** @type {Record<string, unknown>} */
    const payload = {
      op: "document_tools",
      document: this.#requireHandle(),
    };
    if (cursor) {
      payload.cursor = cursor;
    }
    const res = this.#runtime.callSync(payload);
    /** @type {{ tools: any[]; nextCursor?: string; cacheScope?: string }} */
    const page = {
      tools: Array.isArray(res.tools) ? res.tools : [],
    };
    if (res.nextCursor) {
      page.nextCursor = String(res.nextCursor);
    }
    if (res.cacheScope) {
      page.cacheScope = String(res.cacheScope);
    }
    return page;
  }

  /**
   * Looks up a single MCP tool by name, or returns null if absent.
   *
   * @param {string} name
   */
  tool(name) {
    const res = this.#runtime.callSync({
      op: "document_tool",
      document: this.#requireHandle(),
      name,
    });
    return res.tool ?? null;
  }

  /**
   * Invokes a tool directly without MCP HTTP framing.
   *
   * @param {string} name
   * @param {Record<string, unknown>} [args]
   * @param {{ inputs?: Record<string, string | undefined>; transport?: any; signal?: AbortSignal }} [options]
   */
  async callTool(name, args = {}, options = {}) {
    const payload = {
      op: "call_tool",
      document: this.#requireHandle(),
      name,
      arguments: args ?? {},
      inputs: pickInputs(this.#inputNames, options.inputs),
    };
    return this.#runtime.call(payload, {
      transport: options.transport,
      signal: options.signal,
    });
  }

  /**
   * @param {any} request
   * @param {Record<string, string | undefined> | undefined} inputs
   * @param {boolean} stream
   */
  async #mcpPayload(request, inputs, stream) {
    const handle = this.#requireHandle();
    const norm = await normalizeMCPRequest(request);
    /** @type {Record<string, unknown>} */
    const payload = {
      op: "handle_mcp",
      document: handle,
      method: norm.method,
      path: norm.path,
      headers: norm.headers,
      inputs: pickInputs(this.#inputNames, inputs),
    };
    if (norm.body && norm.body.byteLength > 0) {
      payload.body = encodeBase64(norm.body);
    }
    if (stream) {
      payload.stream = true;
    }
    return payload;
  }

  /**
   * Handles a single Streamable HTTP MCP request and returns its buffered HTTP response.
   *
   * @param {any} [request]
   * @param {{ inputs?: Record<string, string | undefined>; transport?: any; signal?: AbortSignal }} [options]
   */
  async handleMCP(request = {}, options = {}) {
    const payload = await this.#mcpPayload(request, options.inputs, false);
    const res = await this.#runtime.call(payload, {
      transport: options.transport,
      signal: options.signal,
    });
    return {
      status: Number(res.status),
      headers: res.headers ?? {},
      body: res.body ? decodeBase64(res.body) : EMPTY_BYTES,
    };
  }

  /**
   * Handles a streaming Streamable HTTP MCP request (including SSE events/stream).
   *
   * @param {any} [request]
   * @param {{ inputs?: Record<string, string | undefined>; transport?: any; signal?: AbortSignal }} [options]
   * @returns {Promise<MCPStream>}
   */
  async handleMCPStream(request = {}, options = {}) {
    const payload = await this.#mcpPayload(request, options.inputs, true);
    return this.#runtime.stream(payload, {
      transport: options.transport,
      signal: options.signal,
    });
  }
}

/**
 * @param {Runtime} rt
 * @param {any} res
 */
function parseCompiled(rt, res) {
  const rawOmitted = Array.isArray(res.omitted) ? res.omitted : [];
  return {
    document: Document._fromMeta(rt, res),
    omitted: rawOmitted.map((o) =>
      Object.freeze({
        operation: String(o.operation),
        reason: String(o.reason),
      }),
    ),
  };
}

/**
 * Compiles an OpenAPI 3.0/3.1/3.2, Swagger 2.0, or OpenCollection 1 document.
 *
 * External HTTPS $ref documents are only fetched when `options.transport` is provided.
 *
 * @param {Uint8Array | string} data
 * @param {{ location?: string; transport?: any; signal?: AbortSignal; runtime?: Runtime }} [options]
 */
export async function compileOpenAPI(data, options = {}) {
  const rt = options.runtime ?? (await defaultRuntime());
  /** @type {Record<string, unknown>} */
  const payload = {
    op: "compile_openapi",
    data: encodeBase64(data),
  };
  if (options.location !== undefined) {
    payload.location = options.location;
  }
  if (options.transport !== undefined) {
    payload.fetch = true;
  }
  const res = await rt.call(payload, {
    transport: options.transport,
    signal: options.signal,
  });
  return parseCompiled(rt, res);
}

/**
 * Compiles a GraphQL schema and trusted operation documents.
 *
 * @param {string} endpoint
 * @param {Uint8Array | string} schema
 * @param {Record<string, Uint8Array | string>} operations
 * @param {{ credential?: any; runtime?: Runtime }} [options]
 */
export async function compileGraphQL(endpoint, schema, operations, options = {}) {
  const rt = options.runtime ?? (await defaultRuntime());
  /** @type {Record<string, string>} */
  const encodedOps = {};
  for (const [name, doc] of Object.entries(operations)) {
    encodedOps[name] = encodeBase64(doc);
  }
  /** @type {Record<string, unknown>} */
  const payload = {
    op: "compile_graphql",
    endpoint,
    schema: encodeBase64(schema),
    operations: encodedOps,
  };
  const cred = serializeCredential(options.credential);
  if (cred !== undefined) {
    payload.credential = cred;
  }
  return parseCompiled(rt, rt.callSync(payload));
}

/**
 * Introspects a GraphQL endpoint and returns its introspection schema JSON bytes.
 *
 * @param {string} endpoint
 * @param {{ credential?: any; inputs?: Record<string, string | undefined>; transport?: any; signal?: AbortSignal; runtime?: Runtime }} [options]
 * @returns {Promise<Uint8Array>}
 */
export async function introspect(endpoint, options = {}) {
  const rt = options.runtime ?? (await defaultRuntime());
  /** @type {Record<string, unknown>} */
  const payload = {
    op: "introspect",
    endpoint,
    inputs: pickOMInputs(options.inputs),
  };
  const cred = serializeCredential(options.credential);
  if (cred !== undefined) {
    payload.credential = cred;
  }
  const res = await rt.call(payload, {
    transport: options.transport,
    signal: options.signal,
  });
  return decodeBase64(res.schema);
}

export {
  MCPStream,
  OMError,
  Runtime,
  createRuntime,
  defaultRuntime,
  discover,
  fetchStreamTransport,
  fetchTransport,
};
