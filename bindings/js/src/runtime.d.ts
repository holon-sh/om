/** Error returned by the om core library or WebAssembly runtime. */
export class OMError extends Error {
  /** Optional JSON-RPC error code (for example `-32602` for invalid params). */
  readonly code?: number;
  constructor(message: string, code?: number);
}

export type HeaderValues = Readonly<Record<string, string | readonly string[]>>;
export type HttpHeaders = Record<string, string[]>;

export interface HttpRequest {
  readonly method: string;
  readonly url: string;
  readonly headers: HttpHeaders;
  readonly body: Uint8Array | null;
  readonly stream: boolean;
}

export interface HttpResponse {
  readonly status: number;
  readonly headers?: HeaderValues | Headers;
  readonly body?: Uint8Array | string | null;
}

export interface HttpStream {
  readonly status: number;
  readonly headers?: HeaderValues | Headers;
  readonly chunks: AsyncIterable<Uint8Array | string>;
  close?: () => Promise<void> | void;
}

/** HTTP transport for buffered requests. Must not follow redirects automatically. */
export type Transport = (
  request: HttpRequest,
  signal?: AbortSignal,
) => Promise<HttpResponse> | HttpResponse;

/** HTTP transport for streaming responses. Must not follow redirects automatically. */
export type StreamTransport = (
  request: HttpRequest,
  signal?: AbortSignal,
) => Promise<HttpStream> | HttpStream;

/** Standard WASI Preview 1 (`wasi_snapshot_preview1`) host interface. */
export interface WasiHost {
  readonly wasiImport: WebAssembly.ModuleImports;
  initialize?: (instance: WebAssembly.Instance) => void;
}

export interface RuntimeOptions {
  /** Pre-compiled WebAssembly.Module or raw `.wasm` bytes. */
  readonly wasm?: WebAssembly.Module | BufferSource;
  /** Filesystem path or `file:` URL to `om.wasm`. */
  readonly wasmPath?: string | URL;
  /** Custom WASI Preview 1 host. Defaults to `node:wasi` when available. */
  readonly wasi?: WasiHost;
}

export interface CallOptions {
  readonly transport?: Transport;
  readonly signal?: AbortSignal;
}

export interface StreamOptions {
  readonly transport?: StreamTransport;
  readonly signal?: AbortSignal;
}

/** Default Fetch transport with `redirect: "manual"` so om's redirect rules apply. */
export function fetchTransport(request: HttpRequest, signal?: AbortSignal): Promise<HttpResponse>;

/** Default Fetch streaming transport with `redirect: "manual"`. */
export function fetchStreamTransport(
  request: HttpRequest,
  signal?: AbortSignal,
): Promise<HttpStream>;

/** Hosts a compiled om WASI Preview 1 WebAssembly reactor instance. */
export class Runtime {
  static create(options?: RuntimeOptions): Promise<Runtime>;
  callSync(payload: Record<string, unknown>): unknown;
  call(payload: Record<string, unknown>, options?: CallOptions): Promise<unknown>;
  stream(payload: Record<string, unknown>, options?: StreamOptions): Promise<MCPStream>;
}

/** Instantiates and initializes a new om WebAssembly reactor Runtime. */
export function createRuntime(options?: RuntimeOptions): Promise<Runtime>;

/** Returns the lazily initialized process-wide default Runtime. */
export function defaultRuntime(): Promise<Runtime>;

/** Streaming MCP HTTP response (supports SSE `events/stream` and unary responses). */
export class MCPStream implements AsyncIterable<Uint8Array>, AsyncDisposable {
  readonly status: number;
  readonly headers: HttpHeaders;
  close(): Promise<void>;
  [Symbol.asyncDispose](): Promise<void>;
  [Symbol.asyncIterator](): AsyncIterator<Uint8Array>;
}
