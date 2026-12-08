import { OMError, type JSONObject, type Runtime, type Transport, defaultRuntime, finish, respond, run, text, utf8, wireHeaders } from "./runtime.js";

export * as discover from "./discover.js";
export type { Offer } from "./discover.js";
export { OMError, type JSONObject, type Transport };

/** The [RFC 8414 §2] issuer of the authorization server that issues an input's access token, and the scopes it needs.
 *
 * [RFC 8414 §2]: https://www.rfc-editor.org/rfc/rfc8414.html#section-2
 */
export interface Authorization {
  issuer: string;
  scopes?: string[];
}

export interface Input {
  name: string;
  default?: string;
  choices?: string[];
  authorization?: Authorization;
}

export interface Omission {
  operation: string;
  reason: string;
}

export type Credential = { kind: "bearer" } | { kind: "apiKeyHeader"; name: string };

export interface ToolsPage extends JSONObject {
  tools: JSONObject[];
  nextCursor?: string;
}

export type Inputs = Record<string, string | undefined>;

export interface CallOptions {
  inputs?: Inputs;
  transport?: Transport;
}

export interface Compiled {
  document: Document;
  omitted: Omission[];
}

interface DocumentMeta {
  document: number;
  title: string;
  version: string;
  description?: string;
  server: string;
  inputs: Input[];
}

const EPHEMERAL_COMPILE_BYTES = 512 * 1024;

const registry = new FinalizationRegistry(closeHandle);

function closeHandle({ runtime, handle }: { runtime: Runtime; handle: number }) {
  try {
    runtime.call({ op: "close_document", document: handle });
  } catch {}
}

function bytes(data: string | Uint8Array): Uint8Array {
  return typeof data === "string" ? utf8(data) : data;
}

function omissions(res: unknown): Omission[] {
  return (res as { omitted: Omission[] }).omitted;
}

export class Document {
  readonly title: string;
  readonly version: string;
  readonly description: string;
  readonly server: string;
  readonly inputs: readonly Input[];
  readonly #runtime: Runtime;
  readonly #handle: number;

  private constructor(runtime: Runtime, meta: DocumentMeta) {
    this.#runtime = runtime;
    this.#handle = meta.document;
    this.title = meta.title;
    this.version = meta.version;
    this.description = meta.description ?? "";
    this.server = meta.server;
    this.inputs = meta.inputs;
    registry.register(this, { runtime, handle: this.#handle }, this);
  }

  /** @internal */
  static fromMeta(runtime: Runtime, meta: unknown): Document {
    return new Document(runtime, meta as DocumentMeta);
  }

  static async fromJSON(model: string | Uint8Array | object, options: { server?: string } = {}): Promise<Document> {
    const runtime = await defaultRuntime();
    const data = ArrayBuffer.isView(model) ? (model as Uint8Array) : utf8(typeof model === "string" ? model : JSON.stringify(model));
    const [meta] = finish(runtime.call({ op: "load_document", server: options.server }, data));
    return Document.fromMeta(runtime, meta);
  }

  toJSON(): JSONObject {
    const [, model] = finish(this.#runtime.call({ op: "document_json", document: this.#handle }));
    return JSON.parse(text(model));
  }

  tools(cursor = ""): ToolsPage {
    return finish(this.#runtime.call({ op: "document_tools", document: this.#handle, cursor }))[0] as ToolsPage;
  }

  tool(name: string): JSONObject | undefined {
    const [res] = finish(this.#runtime.call({ op: "document_tool", document: this.#handle, name }));
    return (res as { tool: JSONObject | null }).tool ?? undefined;
  }

  async callTool(name: string, args: JSONObject = {}, options: CallOptions = {}): Promise<JSONObject> {
    const meta = { op: "call_tool", document: this.#handle, name, arguments: args, inputs: this.#inputs(options.inputs) };
    return (await run(this.#runtime, meta, undefined, options.transport))[0] as JSONObject;
  }

  /** Answers an MCP [Streamable HTTP] request. The response streams as the handler writes it, so an [events/stream]
   * response delivers each event as it arrives; cancelling its body, or aborting the request's signal, ends the
   * upstream stream.
   *
   * [Streamable HTTP]: https://modelcontextprotocol.io/specification/2026-07-28/basic/transports#streamable-http
   * [events/stream]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
   */
  async handleMcp(request: Request, options: CallOptions = {}): Promise<Response> {
    const meta = {
      op: "handle_mcp",
      document: this.#handle,
      method: request.method,
      path: request.url.replace(/^[^:]+:\/\/[^/?#]*/, ""),
      headers: wireHeaders(request.headers),
      inputs: this.#inputs(options.inputs),
      stream: true,
    };
    return respond(this.#runtime, meta, new Uint8Array(await request.arrayBuffer()), options.transport, request.signal);
  }

  close(): void {
    if (registry.unregister(this)) closeHandle({ runtime: this.#runtime, handle: this.#handle });
  }

  #inputs(values: Inputs = {}): Inputs {
    return Object.fromEntries(this.inputs.map(({ name }) => [name, values[name]]));
  }
}

export async function compileOpenAPI(data: string | Uint8Array, options: { location?: string; transport?: Transport } = {}): Promise<Compiled> {
  const raw = bytes(data);
  const runtime = await defaultRuntime();
  const meta = { op: "compile_openapi", location: options.location, fetch: options.transport !== undefined };
  if (raw.length < EPHEMERAL_COMPILE_BYTES) {
    const [res] = await run(runtime, meta, raw, options.transport);
    return { document: Document.fromMeta(runtime, res), omitted: omissions(res) };
  }
  const scratch = await runtime.spawn();
  const [res] = await run(scratch, meta, raw, options.transport);
  const [, model] = finish(scratch.call({ op: "document_json", document: (res as DocumentMeta).document }));
  return { document: await Document.fromJSON(model), omitted: omissions(res) };
}

export async function compileGraphQL(
  endpoint: string,
  schema: string | Uint8Array,
  operations: Record<string, string | Uint8Array>,
  options: { credential?: Credential } = {},
): Promise<Compiled> {
  const runtime = await defaultRuntime();
  const meta = {
    op: "compile_graphql",
    endpoint,
    operations: Object.fromEntries(Object.entries(operations).map(([name, doc]) => [name, typeof doc === "string" ? doc : text(doc)])),
    credential: options.credential,
  };
  const [res] = finish(runtime.call(meta, bytes(schema)));
  return { document: Document.fromMeta(runtime, res), omitted: omissions(res) };
}

export async function introspect(endpoint: string, options: { credential?: Credential; inputs?: Inputs; transport?: Transport } = {}): Promise<Uint8Array> {
  const runtime = await defaultRuntime();
  const inputs = Object.fromEntries(Object.entries(options.inputs ?? {}).filter(([name]) => name.startsWith("OM_")));
  const meta = { op: "introspect", endpoint, inputs, credential: options.credential };
  return (await run(runtime, meta, undefined, options.transport))[1];
}
