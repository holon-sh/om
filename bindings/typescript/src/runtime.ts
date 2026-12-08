import { gunzipSync } from "fflate";

/** An error the om engine returned, with its [JSON-RPC] error code when it has one.
 *
 * [JSON-RPC]: https://www.jsonrpc.org/specification#error_object
 */
export class OMError extends Error {
  readonly code?: number;

  constructor(message: string, code?: number) {
    super(message);
    this.name = "OMError";
    this.code = code;
  }
}

/** Carries om's upstream requests. Each has the [manual redirect mode], so om applies its own redirect rules; a
 * transport must not follow redirects either.
 *
 * [manual redirect mode]: https://fetch.spec.whatwg.org/#concept-request-redirect-mode
 */
export type Transport = (request: Request) => Response | Promise<Response>;

export type JSONObject = { [key: string]: unknown };

type Wire = Record<string, string[]>;

type Step =
  | { state: "done"; result?: unknown }
  | { state: "error"; error: string; code?: number }
  | { state: "http"; task: number; request: { method: string; url: string; headers?: Wire; deadline?: number } }
  | { state: "http_read"; task: number }
  | { state: "write"; task: number; status?: number; headers?: Wire };

interface Resume {
  task: number;
  status?: number;
  headers?: Wire;
  more?: boolean;
  error?: string;
  timeout?: boolean;
  cancel?: boolean;
}

type Bytes = Uint8Array<ArrayBuffer>;
type Frame = [Step, Bytes];

const empty = new Uint8Array(0);
const encoder = new TextEncoder();
const decoder = new TextDecoder();

export const utf8 = (text: string) => encoder.encode(text);
export const text = (data: Uint8Array) => decoder.decode(data);

function failure(step: Step): OMError {
  return step.state === "error" ? new OMError(step.error, step.code) : new OMError(`unexpected ${step.state} step`);
}

export function finish([step, body]: Frame): [unknown, Bytes] {
  if (step.state === "done") return [step.result, body];
  throw failure(step);
}

// Iterating Headers gives each Set-Cookie on its own and combines every other field's values, as [RFC 9110 §5.3]
// allows.
//
// [RFC 9110 §5.3]: https://www.rfc-editor.org/rfc/rfc9110.html#section-5.3
export function wireHeaders(headers: Iterable<[string, string]>): Wire {
  const out: Wire = Object.create(null);
  for (const [name, value] of headers) (out[name] ??= []).push(value);
  return out;
}

function headerPairs(headers: Wire = {}): [string, string][] {
  return Object.entries(headers).flatMap(([name, values]) => values.map((value): [string, string] => [name, value]));
}

const SUCCESS = 0;
const EBADF = 8;
const ENOSYS = 52;
const CLOCK_REALTIME = 0;
const EVENTTYPE_CLOCK = 0;
const SUBSCRIPTION_CLOCK_ABSTIME = 1;
const SUBSCRIPTION_SIZE = 48;
const EVENT_SIZE = 32;

// The [WASI preview1] imports the Go runtime uses, with no arguments, environment or preopened directories, stderr on
// console.error, the clocks from Date.now and randomness from crypto.getRandomValues when there is one, else
// Math.random; any other import is ENOSYS. poll_oneoff cannot block, so it moves the monotonic clock to the earliest
// deadline and a sleep ends at once.
//
// [WASI preview1]: https://github.com/WebAssembly/WASI/blob/main/legacy/preview1/docs.md
function wasi(memory: () => WebAssembly.Memory, imports: WebAssembly.ModuleImportDescriptor[]) {
  const view = () => new DataView(memory().buffer);
  const bytes = (ptr: number, length: number) => new Uint8Array(memory().buffer, ptr, length);
  const realtime = () => BigInt(Date.now()) * 1_000_000n;
  let skew = 0n;
  let last = 0n;
  const monotonic = () => {
    const now = realtime() + skew;
    if (now > last) last = now;
    return last;
  };
  const stderr = new TextDecoder();
  let line = "";
  const none = (count: number, size: number) => {
    view().setUint32(count, 0, true);
    view().setUint32(size, 0, true);
    return SUCCESS;
  };

  const functions: Record<string, (...args: never[]) => number> = {
    args_sizes_get: none,
    environ_sizes_get: none,
    clock_time_get(id: number, _precision: bigint, out: number) {
      view().setBigUint64(out, id === CLOCK_REALTIME ? realtime() : monotonic(), true);
      return SUCCESS;
    },
    random_get(ptr: number, length: number) {
      const out = bytes(ptr, length);
      const crypto = (globalThis as { crypto?: { getRandomValues(array: Uint8Array): unknown } }).crypto;
      if (crypto?.getRandomValues) for (let i = 0; i < length; i += 65536) crypto.getRandomValues(out.subarray(i, i + 65536));
      else for (let i = 0; i < length; i++) out[i] = Math.floor(Math.random() * 256);
      return SUCCESS;
    },
    fd_write(fd: number, iovs: number, count: number, written: number) {
      const v = view();
      let total = 0;
      for (let i = 0; i < count; i++) {
        const ptr = v.getUint32(iovs + i * 8, true);
        const length = v.getUint32(iovs + i * 8 + 4, true);
        if (fd === 2) line += stderr.decode(bytes(ptr, length), { stream: true });
        total += length;
      }
      const lines = line.split("\n");
      line = lines.pop()!;
      for (const complete of lines) console.error(complete);
      v.setUint32(written, total, true);
      return SUCCESS;
    },
    fd_prestat_get: () => EBADF,
    poll_oneoff(subscriptions: number, events: number, count: number, ready: number) {
      const v = view();
      const now = monotonic();
      const deadlines: (bigint | undefined)[] = [];
      let wake: bigint | undefined;
      for (let i = 0; i < count; i++) {
        const sub = subscriptions + i * SUBSCRIPTION_SIZE;
        if (v.getUint8(sub + 8) !== EVENTTYPE_CLOCK) continue;
        const timeout = v.getBigUint64(sub + 24, true);
        const deadline = v.getUint16(sub + 40, true) & SUBSCRIPTION_CLOCK_ABSTIME ? timeout : now + timeout;
        deadlines[i] = deadline;
        if (wake === undefined || deadline < wake) wake = deadline;
      }
      if (wake !== undefined && wake > now) skew += wake - now;
      let n = 0;
      for (let i = 0; i < count; i++) {
        const sub = subscriptions + i * SUBSCRIPTION_SIZE;
        const deadline = deadlines[i];
        if (deadline !== undefined && deadline > wake!) continue;
        const event = events + n++ * EVENT_SIZE;
        bytes(event, EVENT_SIZE).fill(0);
        v.setBigUint64(event, v.getBigUint64(sub, true), true);
        v.setUint16(event + 8, deadline === undefined ? EBADF : SUCCESS, true);
        v.setUint8(event + 10, v.getUint8(sub + 8));
      }
      v.setUint32(ready, n, true);
      return SUCCESS;
    },
    proc_exit(code: number) {
      throw new OMError(`om exited with code ${code}`);
    },
  };

  const module: Record<string, (...args: never[]) => number> = {};
  for (const { name } of imports) module[name] = functions[name] ?? (() => ENOSYS);
  return { wasi_snapshot_preview1: module };
}

let shared: Promise<Runtime> | undefined;

export function defaultRuntime(): Promise<Runtime> {
  return (shared ??= import("om:wasm")
    .then(({ default: gzipped }) => WebAssembly.compile(gunzipSync(gzipped)))
    .then(Runtime.instantiate));
}

interface Exports {
  memory: WebAssembly.Memory;
  _initialize(): void;
  om_alloc(size: number): number;
  om_free(ptr: number): void;
  om_call(ptr: number, length: number): bigint;
  om_resume(ptr: number, length: number): bigint;
}

export class Runtime {
  readonly #module: WebAssembly.Module;
  readonly #exports: Exports;

  private constructor(module: WebAssembly.Module, exports: Exports) {
    this.#module = module;
    this.#exports = exports;
  }

  static async instantiate(module: WebAssembly.Module): Promise<Runtime> {
    let memory: WebAssembly.Memory | undefined;
    const instance = await WebAssembly.instantiate(module, wasi(() => memory!, WebAssembly.Module.imports(module)));
    const exports = instance.exports as unknown as Exports;
    memory = exports.memory;
    exports._initialize();
    return new Runtime(module, exports);
  }

  spawn(): Promise<Runtime> {
    return Runtime.instantiate(this.#module);
  }

  call(meta: object, body: Uint8Array = empty): Frame {
    return this.#raw(this.#exports.om_call, meta, body);
  }

  resume(meta: Resume, body: Uint8Array = empty): Frame {
    return this.#raw(this.#exports.om_resume, meta, body);
  }

  #raw(fn: (ptr: number, length: number) => bigint, meta: object, body: Uint8Array): Frame {
    const { memory, om_alloc, om_free } = this.#exports;
    const json = utf8(JSON.stringify(meta));
    const length = 4 + json.length + body.length;
    const ptr = om_alloc(length);
    let packed: bigint;
    try {
      new DataView(memory.buffer).setUint32(ptr, json.length, true);
      new Uint8Array(memory.buffer, ptr + 4).set(json);
      new Uint8Array(memory.buffer, ptr + 4 + json.length).set(body);
      packed = fn(ptr, length);
    } finally {
      om_free(ptr);
    }
    const out = Number(packed >> 32n);
    try {
      const metaLength = new DataView(memory.buffer).getUint32(out, true);
      const meta = JSON.parse(text(new Uint8Array(memory.buffer, out + 4, metaLength)));
      return [meta, new Uint8Array(memory.buffer.slice(out + 4 + metaLength, out + Number(packed & 0xffffffffn)))];
    } finally {
      om_free(out);
    }
  }
}

const TICK = Symbol("tick");

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message || error.name : String(error);
}

function isTimeout(error: unknown): boolean {
  for (let e = error as { name?: unknown; code?: unknown; cause?: unknown } | undefined; e && typeof e === "object"; e = e.cause as typeof e) {
    if (e.name === "TimeoutError" || (typeof e.code === "string" && e.code.endsWith("TIMEOUT"))) return true;
  }
  return false;
}

// A tick wakes the engine while it waits on a quiet upstream, so an [events/stream] heartbeat goes out on time.
//
// [events/stream]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
class Upstream {
  readonly #reader: ReadableStreamDefaultReader<Uint8Array>;
  #next?: Promise<ReadableStreamReadResult<Uint8Array>>;
  #settled = false;
  #wake?: () => void;

  constructor(body: ReadableStream<Uint8Array>) {
    this.#reader = body.getReader();
  }

  async read(): Promise<ReadableStreamReadResult<Uint8Array> | typeof TICK> {
    if (!this.#next) {
      this.#settled = false;
      this.#next = this.#reader.read();
      const settle = () => {
        this.#settled = true;
        this.#wake?.();
      };
      this.#next.then(settle, settle);
    }
    if (!this.#settled && typeof setTimeout === "function") {
      const settled = await new Promise<boolean>((resolve) => {
        const timer = setTimeout(resolve, 1000, false);
        this.#wake = () => {
          clearTimeout(timer);
          resolve(true);
        };
      });
      this.#wake = undefined;
      if (!settled) return TICK;
    }
    const next = this.#next;
    this.#next = undefined;
    return next;
  }

  cancel(): Promise<void> {
    return this.#reader.cancel().catch(() => {});
  }
}

function abortable(response: Response | Promise<Response>, signal: AbortSignal): Promise<Response> {
  return new Promise((resolve, reject) => {
    const abort = () => reject(signal.reason);
    signal.addEventListener("abort", abort, { once: true });
    Promise.resolve(response).then(
      (answer) => {
        signal.removeEventListener("abort", abort);
        if (signal.aborted) void answer.body?.cancel().catch(() => {});
        else resolve(answer);
      },
      (error) => {
        signal.removeEventListener("abort", abort);
        reject(error);
      },
    );
  });
}

class Exchange {
  readonly #runtime: Runtime;
  readonly #transport: Transport;
  #task?: number;
  #upstream?: Upstream;
  #controller?: AbortController;

  constructor(runtime: Runtime, transport: Transport) {
    this.#runtime = runtime;
    this.#transport = transport;
  }

  start(meta: object, body: Uint8Array): Promise<Frame> {
    return this.#settle(this.#runtime.call(meta, body));
  }

  async written(): Promise<Bytes | undefined> {
    if (this.#task === undefined) return undefined;
    const [step, body] = await this.#settle(this.#runtime.resume({ task: this.#task }));
    if (step.state === "error") throw failure(step);
    return step.state === "write" ? body : undefined;
  }

  async close(): Promise<void> {
    const task = this.#task;
    this.#task = undefined;
    if (task !== undefined) {
      try {
        this.#runtime.resume({ task, cancel: true });
      } catch {}
    }
    this.#controller?.abort();
    await this.#release();
  }

  async #settle([step, body]: Frame): Promise<Frame> {
    try {
      while (step.state === "http" || step.state === "http_read") {
        const { task } = step;
        this.#task = task;
        if (step.state === "http") await this.#release();
        const [reply, replyBody] = await (step.state === "http" ? this.#send(step, body) : this.#read(task))
          .catch((error): [Resume, Uint8Array] => [{ task, error: errorMessage(error), timeout: isTimeout(error) }, empty]);
        if (this.#task === undefined) {
          await this.#release();
          return [{ state: "done" }, empty];
        }
        [step, body] = this.#runtime.resume(reply, replyBody);
      }
    } catch (error) {
      await this.close();
      throw error;
    }
    if (step.state === "write") this.#task = step.task;
    else {
      this.#task = undefined;
      await this.#release();
    }
    return [step, body];
  }

  async #send({ task, request }: Extract<Step, { state: "http" }>, body: Bytes): Promise<[Resume, Uint8Array]> {
    const controller = (this.#controller = new AbortController());
    const expire = () => controller.abort(new DOMException("The deadline passed.", "TimeoutError"));
    const timer = request.deadline && typeof setTimeout === "function" ? setTimeout(expire, request.deadline - Date.now()) : undefined;
    try {
      const init = { method: request.method, headers: headerPairs(request.headers), body: body.length ? body : null, redirect: "manual" as const, signal: controller.signal };
      const response = await abortable(this.#transport(new Request(request.url, init)), controller.signal);
      if (response.body) this.#upstream = new Upstream(response.body);
      return [{ task, status: response.status, headers: wireHeaders(response.headers), more: response.body !== null }, empty];
    } finally {
      clearTimeout(timer);
    }
  }

  async #read(task: number): Promise<[Resume, Uint8Array]> {
    const chunk = await this.#upstream!.read();
    return chunk === TICK ? [{ task, more: true }, empty] : [{ task, more: !chunk.done }, chunk.value ?? empty];
  }

  async #release(): Promise<void> {
    const upstream = this.#upstream;
    this.#upstream = undefined;
    await upstream?.cancel();
  }
}

const fetchTransport: Transport = (request) => fetch(request);

export async function run(runtime: Runtime, meta: object, body: Uint8Array = empty, transport = fetchTransport): Promise<[unknown, Bytes]> {
  return finish(await new Exchange(runtime, transport).start(meta, body));
}

// A response with a [null body status] has no body.
//
// [null body status]: https://fetch.spec.whatwg.org/#null-body-status
const nullBodyStatus = new Set([204, 205, 304]);

function concat(chunks: Uint8Array[]): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(chunks.reduce((length, chunk) => length + chunk.length, 0));
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.length;
  }
  return out;
}

// A [Streamable HTTP] answer is either one JSON body, which is read to its end here so the engine task ends with the
// call, or an event stream, which flows as the handler writes it.
//
// [Streamable HTTP]: https://modelcontextprotocol.io/specification/2026-07-28/basic/transports#sending-messages-to-the-server
export async function respond(runtime: Runtime, meta: object, body: Uint8Array, transport = fetchTransport, signal: AbortSignal): Promise<Response> {
  signal.throwIfAborted();
  const exchange = new Exchange(runtime, transport);
  signal.addEventListener("abort", () => void exchange.close(), { once: true });
  const [head, first] = await exchange.start(meta, body);
  signal.throwIfAborted();
  if (head.state !== "write") throw failure(head);
  const init = { status: head.status, headers: headerPairs(head.headers) };
  if (!head.headers?.["Content-Type"]?.[0]?.startsWith("text/event-stream")) {
    const chunks: Uint8Array[] = [first];
    for (let chunk; (chunk = await exchange.written()) !== undefined; ) chunks.push(chunk);
    signal.throwIfAborted();
    return new Response(nullBodyStatus.has(init.status!) ? null : concat(chunks), init);
  }
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      if (first.length) controller.enqueue(first);
    },
    async pull(controller) {
      const chunk = await exchange.written();
      if (!chunk) return controller.close();
      controller.enqueue(chunk);
    },
    cancel: () => exchange.close(),
  });
  return new Response(stream, init);
}
