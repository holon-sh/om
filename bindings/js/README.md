# @holon-sh/om (JavaScript / TypeScript)

Zero-dependency in-process JavaScript and TypeScript bindings for [`holon-sh/om`](https://github.com/holon-sh/om), built on standard WebAssembly, WASI Preview 1 (`wasi_snapshot_preview1`), and the Fetch API.

## Build the WASM module

From the repository root (requires Go 1.27+):

```sh
./scripts/build-wasm.sh
```

This builds `build/om.wasm`, which is loaded automatically in-tree (or set `OM_WASM_PATH`, place `_om.wasm` alongside `src/runtime.js`, or pass `{ wasm, wasi }` to `createRuntime()`).

## Usage

### OpenAPI

```ts
import { Document, compileOpenAPI, discover } from "@holon-sh/om";

const offers = await discover.offers("https://api.example.com");
const { data, url } = await discover.get(offers[0].url);

const compiled = await compileOpenAPI(data, { location: url });
const model = compiled.document.toJSON();
compiled.document.close();

using doc = await Document.fromJSON(model);
const page = doc.tools();
const result = await doc.callTool("list_widgets", { limit: 10 }, { inputs: process.env });
```

### Streamable HTTP MCP & SSE Events

`handleMCP` and `handleMCPStream` accept either a plain request object or a standard WHATWG `Request`. Default transports use `fetch` with `redirect: "manual"` so `om`'s redirect rules always apply, and every async operation supports `AbortSignal`:

```ts
const resp = await doc.handleMCP(
  {
    method: "POST",
    headers: requestHeaders,
    body: requestBody,
  },
  { inputs: process.env, signal },
);

await using stream = await doc.handleMCPStream(
  {
    method: "POST",
    headers: sseHeaders,
    body: sseBody,
  },
  { inputs: process.env, signal },
);
for await (const chunk of stream) {
  // chunks arrive incrementally as upstream SSE events arrive
}
```

### GraphQL

```ts
import { compileGraphQL, introspect } from "@holon-sh/om";

const credential = { kind: "bearer" } as const;

const schema = await introspect("https://api.github.com/graphql", {
  credential,
  inputs: process.env,
});
const compiled = await compileGraphQL(
  "https://api.github.com/graphql",
  schema,
  { "viewer.graphql": viewerQueryBytes },
  { credential },
);
```

### Custom WASI Preview 1 hosts

Outside Node-compatible runtimes, supply a pre-compiled `WebAssembly.Module` (or `BufferSource`) together with any WASI Preview 1 host (`{ wasiImport, initialize?(instance) }`):

```ts
import { compileOpenAPI, createRuntime } from "@holon-sh/om";

const runtime = await createRuntime({ wasm: wasmModule, wasi: myWasiHost });
const compiled = await compileOpenAPI(spec, { runtime });
```

## Tests

From `bindings/js/` (after `./scripts/build-wasm.sh`):

```sh
node --test test/om.test.mjs
```
