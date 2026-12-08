# @holon-sh/om (TypeScript)

In-process TypeScript bindings for [`holon-sh/om`](https://github.com/holon-sh/om), on the same WebAssembly reactor as the [Python bindings](../python/README.md). No native code, subprocess or runtime dependencies.

```sh
npm install @holon-sh/om
```

## OpenAPI

```ts
import { Document, compileOpenAPI, discover } from "@holon-sh/om";

const [offer] = await discover.offers("https://api.example.com");
const { data, url } = await discover.get(offer.url);

const model = (await compileOpenAPI(data, { location: url })).document.toJSON();

const doc = await Document.fromJSON(model);
const page = doc.tools();
const result = await doc.callTool("list_widgets", { limit: 10 }, { inputs: process.env });
```

## MCP

`handleMcp` answers MCP requests, so a document is a fetch handler:

```ts
export default { fetch: (request: Request) => doc.handleMcp(request, { inputs: process.env }) };
```

`events/stream` responses stream event by event. Cancelling the response, or aborting the request, closes the API's stream.

## Transports

Upstream requests go through `transport`, a function from `Request` to `Response`, global `fetch` by default. Requests have `redirect: "manual"`, so om applies its own redirect rules. To answer them in process, pass your own handler:

```ts
await doc.callTool("list_widgets", {}, { transport: (request) => app.fetch(request) });
```

`compileOpenAPI` fetches external `$ref`s only when given a transport.

The Fetch standard forbids a body on GET or HEAD, so a tool whose GET or HEAD operation requires one fails here. [QUERY](https://www.rfc-editor.org/rfc/rfc10008.html) operations carry a body in every host.

## GraphQL

```ts
import { compileGraphQL, introspect } from "@holon-sh/om";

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

## Sandboxes

Importing `@holon-sh/om` does nothing; the reactor loads on first use. It needs only `WebAssembly`, `Request`, `Response`, `ReadableStream`, `TextEncoder` and `TextDecoder`, so it compiles and answers `tools/list` with no filesystem, network, timers or `crypto`, as in Holon's sandbox.

## Build

From the repository root, with Go 1.27+ and Node 22+:

```sh
./scripts/build-wasm.sh
cd bindings/typescript
npm ci
npm run build
npm test
```

Set `OM_WASM_PATH` to embed another reactor.
