const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();
const EMPTY_BYTES = new Uint8Array(0);
const ASYNC_DISPOSE = Symbol.asyncDispose ?? Symbol.for("Symbol.asyncDispose");

export class OMError extends Error {
  /**
   * @param {string} message
   * @param {number} [code]
   */
  constructor(message, code) {
    super(message);
    this.name = "OMError";
    if (code !== undefined) {
      this.code = code;
    }
  }
}

/**
 * @param {Uint8Array | string} value
 * @returns {Uint8Array}
 */
export function toBytes(value) {
  if (typeof value === "string") {
    return textEncoder.encode(value);
  }
  if (value instanceof Uint8Array) {
    return value;
  }
  throw new TypeError("expected Uint8Array or string");
}

/**
 * @param {Uint8Array | string} value
 * @returns {string}
 */
export function encodeBase64(value) {
  const bytes = toBytes(value);
  if (bytes.byteLength === 0) {
    return "";
  }
  if (typeof bytes.toBase64 === "function") {
    return bytes.toBase64();
  }
  if (typeof Buffer === "function") {
    return Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength).toString("base64");
  }
  let binary = "";
  const chunkSize = 0x8000;
  for (let i = 0; i < bytes.byteLength; i += chunkSize) {
    const slice = bytes.subarray(i, i + chunkSize);
    binary += String.fromCharCode(...slice);
  }
  return btoa(binary);
}

/**
 * @param {string} b64
 * @returns {Uint8Array}
 */
export function decodeBase64(b64) {
  if (!b64) {
    return EMPTY_BYTES;
  }
  if (typeof Uint8Array.fromBase64 === "function") {
    return Uint8Array.fromBase64(b64);
  }
  if (typeof Buffer === "function") {
    const buf = Buffer.from(b64, "base64");
    return new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
  }
  const binary = atob(b64);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

/**
 * @param {Headers} headers
 * @returns {Record<string, string[]>}
 */
export function headersFromFetch(headers) {
  /** @type {Record<string, string[]>} */
  const out = {};
  const setCookies = typeof headers.getSetCookie === "function" ? headers.getSetCookie() : [];
  for (const [key, value] of headers.entries()) {
    if (setCookies.length > 0 && key.toLowerCase() === "set-cookie") {
      continue;
    }
    (out[key] ??= []).push(value);
  }
  if (setCookies.length > 0) {
    out["set-cookie"] = setCookies;
  }
  return out;
}

/**
 * @param {Record<string, string | readonly string[]> | Headers | undefined} headers
 * @returns {Record<string, string[]>}
 */
export function normalizeHeaders(headers) {
  if (!headers) {
    return {};
  }
  if (typeof Headers !== "undefined" && headers instanceof Headers) {
    return headersFromFetch(headers);
  }
  /** @type {Record<string, string[]>} */
  const out = {};
  for (const [key, value] of Object.entries(headers)) {
    if (typeof value === "string") {
      out[key] = [value];
    } else if (Array.isArray(value)) {
      out[key] = value.map(String);
    }
  }
  return out;
}

/**
 * @param {Record<string, readonly string[]>} headers
 * @returns {Headers}
 */
function toFetchHeaders(headers) {
  const out = new Headers();
  for (const [key, values] of Object.entries(headers)) {
    for (const value of values) {
      out.append(key, value);
    }
  }
  return out;
}

/**
 * @param {AbortSignal} signal
 * @returns {unknown}
 */
function abortReason(signal) {
  if (signal.reason !== undefined) {
    return signal.reason;
  }
  if (typeof DOMException !== "undefined") {
    return new DOMException("The operation was aborted.", "AbortError");
  }
  const err = new Error("The operation was aborted.");
  err.name = "AbortError";
  return err;
}

/**
 * @param {unknown} err
 * @returns {boolean}
 */
function isTimeoutError(err) {
  if (err == null || typeof err !== "object") {
    return false;
  }
  const name = /** @type {{ name?: unknown }} */ (err).name;
  if (name === "TimeoutError") {
    return true;
  }
  const code = /** @type {{ code?: unknown }} */ (err).code;
  if (
    code === "ETIMEDOUT" ||
    code === "UND_ERR_CONNECT_TIMEOUT" ||
    code === "UND_ERR_HEADERS_TIMEOUT" ||
    code === "UND_ERR_BODY_TIMEOUT"
  ) {
    return true;
  }
  const cause = /** @type {{ cause?: unknown }} */ (err).cause;
  return cause !== undefined && cause !== err && isTimeoutError(cause);
}

/**
 * @template T
 * @param {Promise<T>} promise
 * @param {AbortSignal | undefined} signal
 * @returns {Promise<T>}
 */
function raceAbort(promise, signal) {
  if (!signal) {
    return promise;
  }
  if (signal.aborted) {
    promise.catch(() => {});
    return Promise.reject(abortReason(signal));
  }
  return new Promise((resolve, reject) => {
    const onAbort = () => reject(abortReason(signal));
    signal.addEventListener("abort", onAbort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener("abort", onAbort);
        resolve(value);
      },
      (err) => {
        signal.removeEventListener("abort", onAbort);
        reject(err);
      },
    );
  });
}

/**
 * @param {{ method: string; url: string; headers: Record<string, string[]>; body?: Uint8Array | null; stream?: boolean }} request
 * @param {AbortSignal | undefined} signal
 * @returns {RequestInit}
 */
function toRequestInit(request, signal) {
  /** @type {RequestInit} */
  const init = {
    method: request.method,
    headers: toFetchHeaders(request.headers),
    redirect: "manual",
  };
  if (request.body && request.body.byteLength > 0) {
    init.body = request.body;
  }
  if (signal) {
    init.signal = signal;
  }
  return init;
}

/**
 * Default Fetch-based HTTP transport with redirects disabled so om's redirect rules apply.
 *
 * @param {{ method: string; url: string; headers: Record<string, string[]>; body?: Uint8Array | null; stream?: boolean }} request
 * @param {AbortSignal} [signal]
 */
export async function fetchTransport(request, signal) {
  const resp = await fetch(request.url, toRequestInit(request, signal));
  const body = new Uint8Array(await resp.arrayBuffer());
  return {
    status: resp.status,
    headers: headersFromFetch(resp.headers),
    body,
  };
}

/**
 * Default Fetch-based streaming HTTP transport with redirects disabled.
 *
 * @param {{ method: string; url: string; headers: Record<string, string[]>; body?: Uint8Array | null; stream?: boolean }} request
 * @param {AbortSignal} [signal]
 */
export async function fetchStreamTransport(request, signal) {
  const resp = await fetch(request.url, toRequestInit(request, signal));
  const headers = headersFromFetch(resp.headers);
  const body = resp.body;
  if (!body) {
    return {
      status: resp.status,
      headers,
      chunks: {
        async *[Symbol.asyncIterator]() {},
      },
      async close() {},
    };
  }

  const reader = body.getReader();
  let closed = false;

  const close = async () => {
    if (closed) {
      return;
    }
    closed = true;
    try {
      await reader.cancel();
    } catch {
      // Ignore cancel errors on already-closed or errored streams.
    } finally {
      try {
        reader.releaseLock();
      } catch {
        // Ignore if already released.
      }
    }
  };

  async function* chunks() {
    try {
      while (!closed) {
        const { value, done } = await reader.read();
        if (done) {
          break;
        }
        if (value && value.byteLength > 0) {
          yield value;
        }
      }
    } finally {
      await close();
    }
  }

  return {
    status: resp.status,
    headers,
    chunks: chunks(),
    close,
  };
}

// --- Wire helpers ---

/**
 * @param {any} raw
 */
function decodeRequest(raw) {
  return {
    method: raw.method,
    url: raw.url,
    headers: raw.headers ?? {},
    body: raw.body ? decodeBase64(raw.body) : null,
    stream: Boolean(raw.stream),
  };
}

/**
 * @param {number} taskId
 * @param {{ status: number; headers?: Record<string, string | readonly string[]> | Headers; body?: Uint8Array | string | null }} resp
 */
function resumeResponse(taskId, resp) {
  /** @type {Record<string, unknown>} */
  const payload = {
    task: taskId,
    status: resp.status,
    headers: normalizeHeaders(resp.headers),
  };
  if (resp.body != null) {
    const bytes = toBytes(resp.body);
    if (bytes.byteLength > 0) {
      payload.body = encodeBase64(bytes);
    }
  }
  return payload;
}

/**
 * @param {number} taskId
 * @param {number} status
 * @param {Record<string, string | readonly string[]> | Headers | undefined} headers
 */
function resumeStreamHead(taskId, status, headers) {
  return {
    task: taskId,
    status,
    headers: normalizeHeaders(headers),
    more: true,
  };
}

/**
 * @param {number} taskId
 * @param {Uint8Array} chunk
 * @param {boolean} more
 */
function resumeChunk(taskId, chunk, more) {
  /** @type {Record<string, unknown>} */
  const payload = { task: taskId, more };
  if (chunk.byteLength > 0) {
    payload.body = encodeBase64(chunk);
  }
  return payload;
}

/**
 * @param {number} taskId
 * @param {unknown} err
 */
function resumeError(taskId, err) {
  let message;
  if (err instanceof Error) {
    message = err.message || err.name;
  } else {
    message = String(err) || "transport error";
  }
  return {
    task: taskId,
    error: message,
    timeout: isTimeoutError(err),
  };
}

/**
 * @param {any} step
 */
function finishStep(step) {
  if (step && step.state === "done") {
    return step.result;
  }
  const code = typeof step?.code === "number" && step.code !== 0 ? step.code : undefined;
  throw new OMError(step?.error ?? "unknown om error", code);
}

// --- WASI & WASM loading ---

async function createDefaultWasi() {
  let wasiModule;
  try {
    wasiModule = await import("node:wasi");
  } catch (err) {
    throw new OMError(
      "no WASI Preview 1 host provided and node:wasi is unavailable; pass { wasm, wasi } to createRuntime()",
    );
  }
  const { WASI } = wasiModule;
  return new WASI({ version: "preview1" });
}

/**
 * @param {string | URL | undefined} wasmPath
 * @returns {Promise<Uint8Array>}
 */
async function loadWasmBytes(wasmPath) {
  let fs;
  try {
    fs = await import("node:fs/promises");
  } catch {
    throw new OMError(
      "no WASM module provided and node:fs/promises is unavailable; pass { wasm, wasi } to createRuntime()",
    );
  }

  if (wasmPath !== undefined) {
    return new Uint8Array(await fs.readFile(wasmPath));
  }

  const envPath = typeof process !== "undefined" ? process.env?.OM_WASM_PATH : undefined;
  if (envPath) {
    return new Uint8Array(await fs.readFile(envPath));
  }

  const candidates = [
    new URL("./_om.wasm", import.meta.url),
    new URL("../../../build/om.wasm", import.meta.url),
  ];

  for (const candidate of candidates) {
    try {
      return new Uint8Array(await fs.readFile(candidate));
    } catch (err) {
      if (err && typeof err === "object" && "code" in err && err.code === "ENOENT") {
        continue;
      }
      throw err;
    }
  }

  throw new OMError(
    `om WASM module not found (checked OM_WASM_PATH, ${candidates[0].pathname}, and ${candidates[1].pathname}); run ./scripts/build-wasm.sh`,
  );
}

/**
 * @param {WebAssembly.Instance} instance
 * @returns {{ memory: WebAssembly.Memory; om_alloc: Function; om_free: Function; om_call: Function; om_resume: Function }}
 */
function validateExports(instance) {
  const exp = instance.exports;
  if (!(exp.memory instanceof WebAssembly.Memory)) {
    throw new OMError("om WASM module is missing exported linear memory");
  }
  for (const name of ["om_alloc", "om_free", "om_call", "om_resume"]) {
    if (typeof exp[name] !== "function") {
      throw new OMError(`om WASM module is missing exported function ${name}`);
    }
  }
  return /** @type {any} */ (exp);
}

/** @type {Promise<Runtime> | null} */
let defaultRuntimePromise = null;

/**
 * Returns the lazily initialized process-wide default Runtime.
 *
 * @returns {Promise<Runtime>}
 */
export function defaultRuntime() {
  if (defaultRuntimePromise === null) {
    defaultRuntimePromise = Runtime.create().catch((err) => {
      defaultRuntimePromise = null;
      throw err;
    });
  }
  return defaultRuntimePromise;
}

/**
 * Hosts a compiled om WASI Preview 1 WebAssembly reactor instance.
 */
export class Runtime {
  /** @type {WebAssembly.Memory} */
  #memory;
  /** @type {(size: number) => number} */
  #alloc;
  /** @type {(ptr: number) => void} */
  #free;
  /** @type {(ptr: number, len: number) => bigint} */
  #callFn;
  /** @type {(ptr: number, len: number) => bigint} */
  #resumeFn;

  /**
   * @param {{ memory: WebAssembly.Memory; om_alloc: (size: number) => number; om_free: (ptr: number) => void; om_call: (ptr: number, len: number) => bigint; om_resume: (ptr: number, len: number) => bigint }} exportsObj
   */
  constructor(exportsObj) {
    this.#memory = exportsObj.memory;
    this.#alloc = exportsObj.om_alloc;
    this.#free = exportsObj.om_free;
    this.#callFn = exportsObj.om_call;
    this.#resumeFn = exportsObj.om_resume;
  }

  /**
   * Instantiates and initializes an om WebAssembly reactor Runtime.
   *
   * @param {{ wasm?: WebAssembly.Module | BufferSource; wasmPath?: string | URL; wasi?: { readonly wasiImport: WebAssembly.ModuleImports; initialize?: (instance: WebAssembly.Instance) => void } }} [options]
   * @returns {Promise<Runtime>}
   */
  static async create(options = {}) {
    const wasi = options.wasi ?? (await createDefaultWasi());
    const module =
      options.wasm instanceof WebAssembly.Module
        ? options.wasm
        : await WebAssembly.compile(options.wasm ?? (await loadWasmBytes(options.wasmPath)));

    const instance = await WebAssembly.instantiate(module, {
      wasi_snapshot_preview1: wasi.wasiImport,
    });

    if (typeof wasi.initialize === "function") {
      wasi.initialize(instance);
    } else if (typeof instance.exports._initialize === "function") {
      instance.exports._initialize();
    }

    return new Runtime(validateExports(instance));
  }

  /**
   * @param {(ptr: number, len: number) => bigint} fn
   * @param {Record<string, unknown>} payload
   * @returns {any}
   */
  #raw(fn, payload) {
    const encoded = textEncoder.encode(JSON.stringify(payload));
    const inPtr = encoded.byteLength > 0 ? this.#alloc(encoded.byteLength) >>> 0 : 0;
    let packed;
    try {
      if (encoded.byteLength > 0) {
        new Uint8Array(this.#memory.buffer, inPtr, encoded.byteLength).set(encoded);
      }
      packed = fn(inPtr, encoded.byteLength);
    } finally {
      if (inPtr !== 0) {
        this.#free(inPtr);
      }
    }

    const unsigned = BigInt.asUintN(64, packed);
    const outPtr = Number(unsigned >> 32n);
    const outLen = Number(unsigned & 0xffffffffn);
    if (outLen === 0) {
      return {};
    }

    let raw;
    try {
      raw = new Uint8Array(this.#memory.buffer, outPtr, outLen).slice();
    } finally {
      if (outPtr !== 0) {
        this.#free(outPtr);
      }
    }
    return JSON.parse(textDecoder.decode(raw));
  }

  /**
   * @internal
   * @param {Record<string, unknown>} payload
   * @returns {any}
   */
  _callRaw(payload) {
    return this.#raw(this.#callFn, payload);
  }

  /**
   * @internal
   * @param {Record<string, unknown>} payload
   * @returns {any}
   */
  _resumeRaw(payload) {
    return this.#raw(this.#resumeFn, payload);
  }

  /**
   * @internal
   * @param {number} taskId
   */
  _cancel(taskId) {
    try {
      this.#raw(this.#resumeFn, { task: taskId, cancel: true });
    } catch {
      // Best-effort cancellation.
    }
  }

  /**
   * @internal
   * @param {number} handle
   */
  _closeDocument(handle) {
    this.callSync({ op: "close_document", document: handle });
  }

  /**
   * Executes a pure (non-I/O) operation synchronously.
   *
   * @param {Record<string, unknown>} payload
   * @returns {any}
   */
  callSync(payload) {
    return finishStep(this.#raw(this.#callFn, payload));
  }

  /**
   * Executes an operation, driving any suspended sans-I/O HTTP steps through the transport.
   *
   * @param {Record<string, unknown>} payload
   * @param {{ transport?: (request: any, signal?: AbortSignal) => Promise<any> | any; signal?: AbortSignal }} [options]
   * @returns {Promise<any>}
   */
  async call(payload, options = {}) {
    const { transport = fetchTransport, signal } = options;
    if (signal?.aborted) {
      throw abortReason(signal);
    }

    let step = this.#raw(this.#callFn, payload);
    /** @type {number | null} */
    let activeTask = step?.state === "http" ? Number(step.task) : null;

    try {
      while (step?.state === "http") {
        const taskId = Number(step.task);
        activeTask = taskId;
        if (signal?.aborted) {
          throw abortReason(signal);
        }

        let resume;
        try {
          const req = decodeRequest(step.request);
          const resp = await raceAbort(Promise.resolve().then(() => transport(req, signal)), signal);
          if (signal?.aborted) {
            throw abortReason(signal);
          }
          resume = resumeResponse(taskId, resp);
        } catch (err) {
          if (signal?.aborted) {
            throw abortReason(signal);
          }
          resume = resumeError(taskId, err);
        }

        step = this.#raw(this.#resumeFn, resume);
        activeTask = step?.state === "http" ? Number(step.task) : null;
      }
    } catch (err) {
      if (activeTask !== null) {
        this._cancel(activeTask);
      }
      throw err;
    }

    return finishStep(step);
  }

  /**
   * Starts a streaming MCP operation and resolves once response headers are ready.
   *
   * @param {Record<string, unknown>} payload
   * @param {{ transport?: (request: any, signal?: AbortSignal) => Promise<any> | any; signal?: AbortSignal }} [options]
   * @returns {Promise<MCPStream>}
   */
  async stream(payload, options = {}) {
    const { transport = fetchStreamTransport, signal } = options;
    const stream = new MCPStream(this, payload, transport, signal);
    await stream._open();
    return stream;
  }
}

/**
 * Convenience alias for `Runtime.create(options)`.
 *
 * @param {Parameters<typeof Runtime.create>[0]} [options]
 * @returns {Promise<Runtime>}
 */
export function createRuntime(options) {
  return Runtime.create(options);
}

/**
 * Streaming MCP HTTP response (supports SSE event streams and unary responses).
 */
export class MCPStream {
  /** @type {Runtime} */
  #runtime;
  /** @type {Record<string, unknown>} */
  #payload;
  /** @type {(request: any, signal?: AbortSignal) => Promise<any> | any} */
  #send;
  /** @type {AbortSignal | undefined} */
  #signal;
  /** @type {(() => void) | null} */
  #onAbort = null;
  /** @type {number | null} */
  #taskId = null;
  /** @type {Uint8Array | null} */
  #pending = null;
  /** @type {boolean} */
  #done = false;
  /** @type {boolean} */
  #aborted = false;
  /** @type {{ close?: () => Promise<void> | void } | null} */
  #upstream = null;
  /** @type {AsyncIterator<Uint8Array> | null} */
  #upstreamIt = null;
  /** @type {number} */
  #status = 200;
  /** @type {Record<string, string[]>} */
  #headers = {};

  /**
   * @param {Runtime} runtime
   * @param {Record<string, unknown>} payload
   * @param {(request: any, signal?: AbortSignal) => Promise<any> | any} send
   * @param {AbortSignal | undefined} signal
   */
  constructor(runtime, payload, send, signal) {
    this.#runtime = runtime;
    this.#payload = payload;
    this.#send = send;
    this.#signal = signal;
  }

  get status() {
    return this.#status;
  }

  get headers() {
    return this.#headers;
  }

  /**
   * @internal
   */
  async _open() {
    if (this.#signal?.aborted) {
      throw abortReason(this.#signal);
    }
    if (this.#signal) {
      this.#onAbort = () => {
        if (!this.#done) {
          this.#aborted = true;
          void this.close();
        }
      };
      this.#signal.addEventListener("abort", this.#onAbort, { once: true });
    }
    const first = await this.#advance(this.#runtime._callRaw(this.#payload));
    if (first && first.byteLength > 0) {
      this.#pending = first;
    }
  }

  #detachAbort() {
    if (this.#signal && this.#onAbort) {
      this.#signal.removeEventListener("abort", this.#onAbort);
      this.#onAbort = null;
    }
  }

  async #closeUpstream() {
    const upstream = this.#upstream;
    this.#upstream = null;
    this.#upstreamIt = null;
    if (upstream && typeof upstream.close === "function") {
      try {
        await upstream.close();
      } catch {
        // Best-effort upstream close.
      }
    }
  }

  /**
   * @param {any} step
   * @returns {Promise<Uint8Array | null>}
   */
  async #advance(step) {
    try {
      while (true) {
        const state = step?.state;
        if (state === "http") {
          await this.#closeUpstream();
          const taskId = Number(step.task);
          this.#taskId = taskId;
          if (this.#signal?.aborted) {
            throw abortReason(this.#signal);
          }

          let resume;
          try {
            const req = decodeRequest(step.request);
            const upstream = await raceAbort(
              Promise.resolve().then(() => this.#send(req, this.#signal)),
              this.#signal,
            );
            if (this.#done || this.#signal?.aborted) {
              if (upstream && typeof upstream.close === "function") {
                try {
                  await upstream.close();
                } catch {
                  // Best-effort upstream close.
                }
              }
              if (this.#signal?.aborted) {
                throw abortReason(this.#signal);
              }
              return null;
            }
            this.#upstream = upstream;
            this.#upstreamIt = upstream.chunks[Symbol.asyncIterator]();
            resume = resumeStreamHead(taskId, upstream.status, upstream.headers);
          } catch (err) {
            if (this.#signal?.aborted) {
              throw abortReason(this.#signal);
            }
            resume = resumeError(taskId, err);
          }
          if (this.#done) {
            return null;
          }
          step = this.#runtime._resumeRaw(resume);
        } else if (state === "http_read") {
          const taskId = Number(step.task);
          this.#taskId = taskId;
          if (this.#signal?.aborted) {
            throw abortReason(this.#signal);
          }

          let resume;
          if (!this.#upstreamIt) {
            resume = resumeChunk(taskId, EMPTY_BYTES, false);
          } else {
            try {
              const next = await raceAbort(this.#upstreamIt.next(), this.#signal);
              if (this.#signal?.aborted) {
                throw abortReason(this.#signal);
              }
              if (next.done) {
                await this.#closeUpstream();
                resume = resumeChunk(taskId, EMPTY_BYTES, false);
              } else {
                resume = resumeChunk(taskId, toBytes(next.value), true);
              }
            } catch (err) {
              await this.#closeUpstream();
              if (this.#signal?.aborted) {
                throw abortReason(this.#signal);
              }
              resume = resumeError(taskId, err);
            }
          }
          if (this.#done) {
            return null;
          }
          step = this.#runtime._resumeRaw(resume);
        } else if (state === "write") {
          this.#taskId = Number(step.task);
          if (step.status) {
            this.#status = Number(step.status);
          }
          if (step.headers != null) {
            this.#headers = step.headers;
          }
          return step.body ? decodeBase64(step.body) : EMPTY_BYTES;
        } else {
          await this.#closeUpstream();
          this.#detachAbort();
          this.#taskId = null;
          this.#done = true;
          if (state !== "done") {
            finishStep(step);
          }
          return null;
        }
      }
    } catch (err) {
      await this.close();
      throw err;
    }
  }

  /**
   * Cancels any suspended task and closes the upstream HTTP stream. Idempotent.
   */
  async close() {
    this.#detachAbort();
    const taskId = this.#taskId;
    this.#taskId = null;
    this.#done = true;
    this.#pending = null;
    if (taskId !== null) {
      this.#runtime._cancel(taskId);
    }
    await this.#closeUpstream();
  }

  async [ASYNC_DISPOSE]() {
    await this.close();
  }

  /**
   * @returns {AsyncIterator<Uint8Array>}
   */
  [Symbol.asyncIterator]() {
    return {
      next: async () => {
        if (this.#aborted && this.#signal) {
          throw abortReason(this.#signal);
        }
        if (this.#pending !== null) {
          const chunk = this.#pending;
          this.#pending = null;
          return { value: chunk, done: false };
        }
        while (!this.#done && this.#taskId !== null) {
          if (this.#signal?.aborted) {
            this.#aborted = true;
            await this.close();
            throw abortReason(this.#signal);
          }
          const step = this.#runtime._resumeRaw({ task: this.#taskId });
          const chunk = await this.#advance(step);
          if (chunk === null) {
            if (this.#aborted && this.#signal) {
              throw abortReason(this.#signal);
            }
            return { value: undefined, done: true };
          }
          if (chunk.byteLength > 0) {
            return { value: chunk, done: false };
          }
        }
        if (this.#aborted && this.#signal) {
          throw abortReason(this.#signal);
        }
        return { value: undefined, done: true };
      },
      return: async () => {
        await this.close();
        return { value: undefined, done: true };
      },
      throw: async (err) => {
        await this.close();
        throw err;
      },
    };
  }
}
