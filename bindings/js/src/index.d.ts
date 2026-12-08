import type * as discoverNamespace from "./discover.js";
import type {
  HeaderValues,
  HttpHeaders,
  MCPStream,
  Runtime,
  StreamTransport,
  Transport,
} from "./runtime.js";

export type {
  DiscoveredDocument,
  DiscoverOptions,
  Offer,
} from "./discover.js";
export type {
  CallOptions,
  HeaderValues,
  HttpHeaders,
  HttpRequest,
  HttpResponse,
  HttpStream,
  RuntimeOptions,
  StreamOptions,
  StreamTransport,
  Transport,
  WasiHost,
} from "./runtime.js";

export {
  MCPStream,
  OMError,
  Runtime,
  createRuntime,
  defaultRuntime,
  fetchStreamTransport,
  fetchTransport,
} from "./runtime.js";

export declare const discover: typeof discoverNamespace;

export interface Authorization {
  readonly issuer: string;
  readonly scopes: readonly string[];
}

export interface Input {
  readonly name: string;
  readonly default?: string;
  readonly choices?: readonly string[];
  readonly authorization?: Authorization;
}

export interface Omission {
  readonly operation: string;
  readonly reason: string;
}

export type Credential =
  | { readonly kind: "bearer" }
  | { readonly kind: "apiKeyHeader"; readonly name: string };

export type Inputs = Readonly<Record<string, string | undefined>>;

export interface Tool {
  readonly name: string;
  readonly title?: string;
  readonly description?: string;
  readonly inputSchema: Record<string, unknown>;
  readonly outputSchema?: Record<string, unknown>;
  readonly annotations?: Record<string, unknown>;
  readonly [key: string]: unknown;
}

export interface ToolsPage {
  readonly tools: Tool[];
  readonly nextCursor?: string;
  readonly cacheScope?: string;
}

export type ToolContent = Record<string, unknown>;

export interface ToolResult {
  readonly content?: ToolContent[];
  readonly structuredContent?: unknown;
  readonly isError?: boolean;
  readonly [key: string]: unknown;
}

export interface MCPRequest {
  readonly method?: string;
  readonly path?: string;
  readonly headers?: HeaderValues | Headers;
  readonly body?: Uint8Array | string;
}

export interface MCPResponse {
  readonly status: number;
  readonly headers: HttpHeaders;
  readonly body: Uint8Array;
}

export interface DocumentFromJSONOptions {
  readonly server?: string;
  readonly runtime?: Runtime;
}

export interface CallToolOptions {
  readonly inputs?: Inputs;
  readonly transport?: Transport;
  readonly signal?: AbortSignal;
}

export interface HandleMCPOptions {
  readonly inputs?: Inputs;
  readonly transport?: Transport;
  readonly signal?: AbortSignal;
}

export interface HandleMCPStreamOptions {
  readonly inputs?: Inputs;
  readonly transport?: StreamTransport;
  readonly signal?: AbortSignal;
}

export interface Compiled {
  readonly document: Document;
  readonly omitted: readonly Omission[];
}

export interface CompileOpenAPIOptions {
  readonly location?: string;
  readonly transport?: Transport;
  readonly signal?: AbortSignal;
  readonly runtime?: Runtime;
}

export interface CompileGraphQLOptions {
  readonly credential?: Credential;
  readonly runtime?: Runtime;
}

export interface IntrospectOptions {
  readonly credential?: Credential;
  readonly inputs?: Inputs;
  readonly transport?: Transport;
  readonly signal?: AbortSignal;
  readonly runtime?: Runtime;
}

/** An immutable compiled API model held in-process in the om WASM runtime. */
export class Document implements Disposable {
  readonly title: string;
  readonly version: string;
  readonly description: string;
  readonly server: string;
  readonly inputs: readonly Input[];

  /** Loads a serialized Document JSON model, optionally overriding its server URL. */
  static fromJSON(
    model: Uint8Array | string | Record<string, unknown>,
    options?: DocumentFromJSONOptions,
  ): Promise<Document>;

  /** Releases the document handle in the WASM runtime. Idempotent. */
  close(): void;
  [Symbol.dispose](): void;

  /** Serializes the compiled Document to its portable JSON model bytes. */
  toJSON(): Uint8Array;

  /** Lists a page of MCP tools defined by this Document. */
  tools(cursor?: string): ToolsPage;

  /** Looks up a single MCP tool by name, or returns `null` if absent. */
  tool(name: string): Tool | null;

  /** Invokes a tool directly without MCP HTTP framing. */
  callTool(
    name: string,
    args?: Record<string, unknown>,
    options?: CallToolOptions,
  ): Promise<ToolResult>;

  /** Handles a single Streamable HTTP MCP request and returns its buffered HTTP response. */
  handleMCP(request?: MCPRequest | Request, options?: HandleMCPOptions): Promise<MCPResponse>;

  /** Handles a streaming Streamable HTTP MCP request (including SSE `events/stream`). */
  handleMCPStream(
    request?: MCPRequest | Request,
    options?: HandleMCPStreamOptions,
  ): Promise<MCPStream>;
}

/**
 * Compiles an OpenAPI 3.0/3.1/3.2, Swagger 2.0, or OpenCollection 1 document.
 *
 * External HTTPS `$ref` documents are only fetched when `options.transport` is provided.
 */
export function compileOpenAPI(
  data: Uint8Array | string,
  options?: CompileOpenAPIOptions,
): Promise<Compiled>;

/** Compiles a GraphQL schema and trusted operation documents. */
export function compileGraphQL(
  endpoint: string,
  schema: Uint8Array | string,
  operations: Readonly<Record<string, Uint8Array | string>>,
  options?: CompileGraphQLOptions,
): Promise<Compiled>;

/** Introspects a GraphQL endpoint and returns its introspection schema JSON bytes. */
export function introspect(endpoint: string, options?: IntrospectOptions): Promise<Uint8Array>;
