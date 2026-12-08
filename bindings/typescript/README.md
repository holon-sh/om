# holon-om (TypeScript)

In-process TypeScript bindings for [`holon-sh/om`](https://github.com/holon-sh/om), powered by the same portable WebAssembly (`wasip1/wasm`) reactor as the [Python bindings](../python/README.md), running on the JavaScript engine's own `WebAssembly`. No native code, no subprocess, no runtime dependencies.

## Build

From the repository root (requires Go 1.27+ and Node 22+):

```sh
./scripts/build-wasm.sh
cd bindings/typescript
npm ci
npm run build
npm test
```

`npm run build` embeds `build/om.wasm`, gzipped, in a chunk of `dist/` that loads on first use; set `OM_WASM_PATH` to embed another build.

## Usage

### Serve an API as MCP

```ts
import { compileOpenAPI } from "holon-om";

const { document } = await compileOpenAPI(spec);

export default { fetch: (request: Request) => document.handleMcp(request, { inputs: process.env }) };
```

`handleMcp` answers MCP Streamable HTTP requests. Its response streams as the handler writes it, so an `events/stream` response delivers each event as the API sends it, with heartbeats while the API is quiet; cancelling the response body, or aborting the request's signal, ends the upstream stream.

### OpenAPI

```ts
import { Document, compileOpenAPI, discover } from "holon-om";

const [offer] = await discover.offers("https://api.example.com");
const { data, url } = await discover.get(offer.url);

const { document, omitted } = await compileOpenAPI(data, { location: url });
const model = document.toJSON();

const doc = await Document.fromJSON(model);
const page = doc.tools();
const result = await doc.callTool("list_widgets", { limit: 10 }, { inputs: process.env });
```

`compileOpenAPI` fetches external `$ref`s only when given a `transport`, such as `{ transport: fetch }`. A document is released when it is garbage collected, or by `doc.close()`.

### Transports

Every call that reaches an API sends its requests through a `transport`, a function from a `Request` to a `Response`, global `fetch` by default. Each request has `redirect: "manual"`, so om applies its own redirect rules; a transport must not follow redirects either. An upstream event stream is read as its body arrives.

Because a transport is a plain function, a host can answer om's requests in process, without HTTP:

```ts
const result = await doc.callTool("list_widgets", {}, { transport: (request) => app.fetch(request) });
```

### GraphQL

```ts
import { compileGraphQL, introspect } from "holon-om";

const schema = await introspect("https://api.github.com/graphql", {
  credential: { kind: "bearer" },
  inputs: process.env,
});
const { document } = await compileGraphQL(
  "https://api.github.com/graphql",
  schema,
  { "viewer.graphql": viewerQuery },
  { credential: { kind: "bearer" } },
);
```

### Where it runs

Importing `holon-om` does nothing: the reactor is decoded and instantiated on first use. The package reads only `WebAssembly`, `Request`, `Response`, `ReadableStream`, `TextEncoder` and `TextDecoder` from the global scope, and looks up `fetch` only to send a request and `setTimeout` only while an event stream waits on its API. Randomness comes from `crypto.getRandomValues` when there is one and `Math.random` otherwise, and the clock from `Date.now`. So a document compiles and answers `tools/list` where there is no filesystem, network, timers or `crypto`, such as the sandbox Holon evaluates an app's entry in.
