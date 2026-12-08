import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import http from "node:http";
import { describe, it } from "node:test";
import { WASI } from "node:wasi";

import {
  Document,
  OMError,
  compileGraphQL,
  compileOpenAPI,
  createRuntime,
  discover,
  fetchStreamTransport,
  fetchTransport,
  introspect,
} from "../src/index.js";

const textDecoder = new TextDecoder();
const ROOT = new URL("../../../", import.meta.url);
const WIDGETS_YAML = new Uint8Array(await readFile(new URL("testdata/widgets.yaml", ROOT)));
const WASM_PATH = new URL("build/om.wasm", ROOT);

const SSE_SPEC = JSON.stringify({
  openapi: "3.2.0",
  info: { title: "Events", version: "1" },
  servers: [{ url: "https://events.example.test" }],
  paths: {
    "/ping": {
      get: { operationId: "ping", responses: { 200: { description: "ok" } } },
    },
    "/updates": {
      get: {
        operationId: "updates",
        responses: {
          200: {
            description: "stream",
            content: {
              "text/event-stream": {
                itemSchema: {
                  type: "object",
                  properties: {
                    data: {
                      contentMediaType: "application/json",
                      contentSchema: { type: "object" },
                    },
                  },
                },
              },
            },
          },
        },
      },
    },
  },
});

const SSE_REQ_BODY = JSON.stringify({
  jsonrpc: "2.0",
  id: 1,
  method: "events/stream",
  params: {
    _meta: {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientCapabilities": {},
    },
    name: "updates",
    arguments: {},
  },
});

const SSE_REQ_HEADERS = {
  "Content-Type": "application/json",
  Accept: "application/json, text/event-stream",
  "MCP-Protocol-Version": "2026-07-28",
  "Mcp-Method": "events/stream",
  "Mcp-Name": "updates",
};

describe("OpenAPI compile, model round-trip, tools, and callTool", () => {
  it("compiles OpenAPI, round-trips JSON model with server override, lists tools, and calls tools", async () => {
    const seen = [];
    const mockTransport = (req) => {
      seen.push(req);
      return {
        status: 200,
        headers: { "Content-Type": ["application/json"] },
        body: '"widget-ok"',
      };
    };

    const compiled = await compileOpenAPI(WIDGETS_YAML);
    let modelBytes;
    try {
      assert.equal(compiled.document.title, "Widgets");
      assert.equal(compiled.document.version, "1");
      assert.equal(compiled.document.description, "Example API");
      const regionInput = compiled.document.inputs.find((i) => i.name === "OM_REGION");
      assert.ok(regionInput);
      assert.equal(regionInput.default, "us");
      assert.deepEqual(regionInput.choices, ["us", "eu"]);
      modelBytes = compiled.document.toJSON();
    } finally {
      compiled.document.close();
    }

    // Round-trip from Uint8Array with server override.
    const doc = await Document.fromJSON(modelBytes, {
      server: "https://override.example.test/api",
    });
    try {
      assert.equal(doc.title, "Widgets");
      assert.equal(doc.server, "https://override.example.test/api");

      const page = doc.tools();
      assert.ok(page.tools.some((t) => t.name === "_constructor"));
      assert.equal(page.cacheScope, "public");
      assert.ok(doc.tool("_constructor") !== null);
      assert.equal(doc.tool("missing"), null);

      assert.throws(
        () => doc.tools("bad"),
        (err) => err instanceof OMError && err.code === -32602,
      );

      const result = await doc.callTool(
        "_constructor",
        { id: "a/b" },
        {
          inputs: { OM_WIDGET_KEY: "secret", UNRELATED_SECRET: "do-not-send" },
          transport: mockTransport,
        },
      );
      assert.ok(!result.isError);
      assert.deepEqual(result.content, [{ type: "text", text: '"widget-ok"' }]);
      assert.equal(seen.length, 1);
      assert.equal(seen[0].method, "GET");
      assert.equal(seen[0].url, "https://override.example.test/api/widgets/a%2Fb");
      assert.deepEqual(seen[0].headers["X-Widget-Key"], ["secret"]);

      // Timeout error from transport surfaces as a tool error result.
      const timedOut = await doc.callTool(
        "_constructor",
        { id: "abc" },
        {
          inputs: { OM_WIDGET_KEY: "secret" },
          transport: () => {
            const err = new Error("upstream timed out");
            err.name = "TimeoutError";
            throw err;
          },
        },
      );
      assert.equal(timedOut.isError, true);
    } finally {
      doc.close();
    }

    // Round-trip from parsed plain JS object as well.
    const parsedModel = JSON.parse(textDecoder.decode(modelBytes));
    const docFromObj = await Document.fromJSON(parsedModel);
    try {
      assert.equal(docFromObj.title, "Widgets");
      assert.ok(docFromObj.tool("_constructor") !== null);
    } finally {
      docFromObj.close();
    }
  });

  it("paginates tools() across multiple cursors when tool catalog exceeds one page", async () => {
    const bigDescription = "d".repeat(60_000);
    const paths = {};
    for (let i = 0; i < 8; i++) {
      paths[`/op${i}`] = {
        get: {
          operationId: `op_${i}`,
          description: bigDescription,
          responses: { 200: { description: "ok" } },
        },
      };
    }
    const spec = JSON.stringify({
      openapi: "3.1.0",
      info: { title: "Paged", version: "1" },
      servers: [{ url: "https://paged.example.test" }],
      paths,
    });

    const { document: doc } = await compileOpenAPI(spec);
    try {
      const seenNames = [];
      let pages = 0;
      let cursor = "";
      do {
        const page = doc.tools(cursor);
        pages++;
        for (const t of page.tools) {
          seenNames.push(t.name);
        }
        cursor = page.nextCursor ?? "";
      } while (cursor);

      assert.ok(pages >= 2, `expected multiple pages, got ${pages}`);
      assert.equal(seenNames.length, 8);
    } finally {
      doc.close();
    }
  });

  it("fetches external OpenAPI $refs only when transport is provided", async () => {
    const spec = [
      'openapi: "3.1.0"',
      'info: {title: Pets, version: "1.0"}',
      'servers: [{url: "https://api.example.test"}]',
      "paths:",
      "  /pets/{id}:",
      "    get:",
      "      operationId: getPet",
      '      parameters: [{$ref: "https://api.example.test/schemas/params.yaml#/id"}]',
      '      responses: {"200": {description: ok, content: {application/json: {schema: {type: string}}}}}',
    ].join("\n");
    const externalParams = "id: {name: id, in: path, required: true, schema: {type: integer}}\n";
    const seenUrls = [];

    const mockTransport = (req) => {
      seenUrls.push(req.url);
      if (req.url === "https://api.example.test/schemas/params.yaml") {
        return {
          status: 200,
          headers: { "Content-Type": ["application/yaml"] },
          body: externalParams,
        };
      }
      return { status: 404 };
    };

    await assert.rejects(
      () => compileOpenAPI(spec),
      (err) => err instanceof OMError,
    );

    const { document: doc } = await compileOpenAPI(spec, { transport: mockTransport });
    try {
      const tool = doc.tool("getPet");
      assert.ok(tool !== null);
      assert.equal(tool.inputSchema.properties.id.type, "integer");
    } finally {
      doc.close();
    }
    assert.deepEqual(seenUrls, ["https://api.example.test/schemas/params.yaml"]);
  });
});

describe("GraphQL introspect, compileGraphQL, and callTool", () => {
  it("introspects, compiles, and invokes GraphQL operations with bearer and apiKeyHeader credentials", async () => {
    const schemaPayload = JSON.stringify({
      data: {
        __schema: {
          queryType: { name: "Query" },
          types: [
            {
              kind: "OBJECT",
              name: "Query",
              fields: [
                {
                  name: "hello",
                  args: [],
                  type: { kind: "SCALAR", name: "String" },
                },
              ],
            },
            { kind: "SCALAR", name: "String" },
          ],
        },
      },
    });

    const mockGraphQL = (req) => {
      assert.deepEqual(req.headers.Authorization, ["Bearer tok"]);
      const body = textDecoder.decode(req.body ?? new Uint8Array());
      if (body.includes("IntrospectionFields")) {
        return {
          status: 200,
          headers: { "Content-Type": ["application/json"] },
          body: '{"data":{"__schema":{"types":[]}}}',
        };
      }
      if (body.includes("IntrospectionQuery")) {
        return {
          status: 200,
          headers: { "Content-Type": ["application/json"] },
          body: schemaPayload,
        };
      }
      return {
        status: 200,
        headers: { "Content-Type": ["application/json"] },
        body: '{"data":{"hello":"hi"}}',
      };
    };

    const schema = await introspect("https://api.example.test/graphql", {
      credential: { kind: "bearer" },
      inputs: { OM_TOKEN: "tok" },
      transport: mockGraphQL,
    });
    assert.ok(schema instanceof Uint8Array);
    assert.ok(schema.byteLength > 0);

    const compiled = await compileGraphQL(
      "https://api.example.test/graphql",
      schema,
      { "hello.graphql": "query Hello { hello }" },
      { credential: { kind: "bearer" } },
    );
    try {
      const result = await compiled.document.callTool(
        "Hello",
        {},
        { inputs: { OM_TOKEN: "tok" }, transport: mockGraphQL },
      );
      assert.ok(!result.isError);
      assert.deepEqual(result.structuredContent, { data: { hello: "hi" } });
    } finally {
      compiled.document.close();
    }

    // Verify apiKeyHeader credential variant as well.
    let seenApiKeyHeader;
    const compiledKey = await compileGraphQL(
      "https://api.example.test/graphql",
      schema,
      { "hello.graphql": "query Hello { hello }" },
      { credential: { kind: "apiKeyHeader", name: "X-API-Key" } },
    );
    try {
      const result = await compiledKey.document.callTool(
        "Hello",
        {},
        {
          inputs: { OM_X_API_KEY: "key-123" },
          transport: (req) => {
            seenApiKeyHeader = req.headers["X-Api-Key"];
            return {
              status: 200,
              headers: { "Content-Type": ["application/json"] },
              body: '{"data":{"hello":"keyed"}}',
            };
          },
        },
      );
      assert.ok(!result.isError);
      assert.deepEqual(seenApiKeyHeader, ["key-123"]);
      assert.deepEqual(result.structuredContent, { data: { hello: "keyed" } });
    } finally {
      compiledKey.document.close();
    }
  });
});

describe("discover", () => {
  it("discovers offers and fetches the OpenAPI document", async () => {
    const mockDiscovery = (req) => {
      if (req.url === "https://api.example.test") {
        return {
          status: 200,
          headers: { Link: ['</openapi.yaml>; rel="service-desc"'] },
          body: "",
        };
      }
      if (req.url === "https://api.example.test/openapi.yaml") {
        return {
          status: 200,
          headers: { "Content-Type": ["application/openapi+yaml"] },
          body: WIDGETS_YAML,
        };
      }
      return { status: 404 };
    };

    const found = await discover.offers("https://api.example.test", {
      transport: mockDiscovery,
    });
    assert.deepEqual(
      found.map((o) => o.url),
      ["https://api.example.test/openapi.yaml"],
    );

    const fetched = await discover.get(found[0].url, { transport: mockDiscovery });
    assert.equal(fetched.url, "https://api.example.test/openapi.yaml");
    assert.deepEqual(fetched.data, WIDGETS_YAML);
  });
});

describe("handleMCP and handleMCPStream", () => {
  it("handles JSON MCP requests via plain object and WHATWG Request", async () => {
    const { document: doc } = await compileOpenAPI(WIDGETS_YAML);
    try {
      const mockTransport = () => ({
        status: 200,
        headers: { "Content-Type": ["application/json"] },
        body: '"mcp-ok"',
      });

      const body = JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: {
          _meta: {
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientCapabilities": {},
          },
          name: "_constructor",
          arguments: { id: "abc" },
        },
      });
      const headers = {
        "Content-Type": "application/json",
        Accept: "application/json, text/event-stream",
        "MCP-Protocol-Version": "2026-07-28",
        "Mcp-Method": "tools/call",
        "Mcp-Name": "_constructor",
      };

      const resp = await doc.handleMCP(
        { method: "POST", headers, body },
        { inputs: { OM_WIDGET_KEY: "secret" }, transport: mockTransport },
      );
      assert.equal(resp.status, 200);
      assert.deepEqual(JSON.parse(textDecoder.decode(resp.body)).result.content, [
        { type: "text", text: '"mcp-ok"' },
      ]);

      const whatwgReq = new Request("https://local.test/mcp", {
        method: "POST",
        headers,
        body,
      });
      const resp2 = await doc.handleMCP(whatwgReq, {
        inputs: { OM_WIDGET_KEY: "secret" },
        transport: mockTransport,
      });
      assert.equal(resp2.status, 200);
      assert.deepEqual(JSON.parse(textDecoder.decode(resp2.body)).result.content, [
        { type: "text", text: '"mcp-ok"' },
      ]);
    } finally {
      doc.close();
    }
  });

  it("streams SSE chunks incrementally before upstream EOF and cleans up on early break", async () => {
    const { document: doc } = await compileOpenAPI(SSE_SPEC);
    try {
      // Non-streaming handleMCP must reject events/stream.
      await assert.rejects(
        () => doc.handleMCP({ method: "POST", headers: SSE_REQ_HEADERS, body: SSE_REQ_BODY }),
        (err) => err instanceof OMError,
      );

      // Gate event 2 behind a deferred promise to prove event 1 arrives BEFORE upstream EOF.
      let releaseSecondEvent;
      const secondEventGate = new Promise((resolve) => {
        releaseSecondEvent = resolve;
      });
      let upstreamClosed = false;

      const streamTransport = (req) => {
        assert.equal(req.stream, true);
        async function* chunks() {
          yield 'id: 1\ndata: {"v":"ev1"}\n\n';
          await secondEventGate;
          yield 'id: 2\ndata: {"v":"ev2"}\n\n';
        }
        return {
          status: 200,
          headers: { "Content-Type": ["text/event-stream"] },
          chunks: chunks(),
          close: () => {
            upstreamClosed = true;
          },
        };
      };

      const stream = await doc.handleMCPStream(
        { method: "POST", headers: SSE_REQ_HEADERS, body: SSE_REQ_BODY },
        { transport: streamTransport },
      );
      assert.equal(stream.status, 200);

      let collected = "";
      for await (const chunk of stream) {
        collected += textDecoder.decode(chunk);
        if (collected.includes("ev1")) {
          // Break BEFORE secondEventGate resolves — proves incremental delivery AND early close!
          break;
        }
      }
      assert.ok(collected.includes("ev1"), `expected ev1 before EOF, got: ${collected}`);
      assert.equal(upstreamClosed, true);
      releaseSecondEvent();

      // Full stream consumption to EOF also closes upstream cleanly.
      let eofClosed = false;
      const eofStream = await doc.handleMCPStream(
        { method: "POST", headers: SSE_REQ_HEADERS, body: SSE_REQ_BODY },
        {
          transport: () => ({
            status: 200,
            headers: { "Content-Type": ["text/event-stream"] },
            chunks: (async function* () {
              yield 'id: 7\ndata: {"v":"ev7"}\n\n';
            })(),
            close: () => {
              eofClosed = true;
            },
          }),
        },
      );
      let eofText = "";
      for await (const chunk of eofStream) {
        eofText += textDecoder.decode(chunk);
      }
      assert.ok(eofText.includes("ev7"));
      assert.equal(eofClosed, true);
    } finally {
      doc.close();
    }
  });

  it("cancels an in-flight handleMCPStream and closes upstream when AbortSignal aborts", async () => {
    const { document: doc } = await compileOpenAPI(SSE_SPEC);
    try {
      let upstreamClosed = false;
      const controller = new AbortController();

      const stream = await doc.handleMCPStream(
        { method: "POST", headers: SSE_REQ_HEADERS, body: SSE_REQ_BODY },
        {
          signal: controller.signal,
          transport: () => ({
            status: 200,
            headers: { "Content-Type": ["text/event-stream"] },
            chunks: (async function* () {
              yield 'id: 1\ndata: {"v":"first"}\n\n';
              // Hang indefinitely until aborted.
              await new Promise(() => {});
            })(),
            close: () => {
              upstreamClosed = true;
            },
          }),
        },
      );

      const seen = [];
      await assert.rejects(
        async () => {
          for await (const chunk of stream) {
            const text = textDecoder.decode(chunk);
            seen.push(text);
            if (text.includes("first")) {
              setTimeout(() => controller.abort(new Error("client disconnected")), 10);
            }
          }
        },
        (err) => err instanceof Error && err.message === "client disconnected",
      );
      assert.ok(seen.join("").includes("first"));
      assert.equal(upstreamClosed, true);
    } finally {
      doc.close();
    }
  });
});

describe("Concurrency, AbortSignal, Fetch transports, custom WASI, and Document lifecycle", () => {
  it("interleaves concurrent async callTool invocations on one Runtime without cross-talk", async () => {
    const runtime = await createRuntime({ wasmPath: WASM_PATH });
    const { document: doc } = await compileOpenAPI(WIDGETS_YAML, { runtime });
    try {
      let resolveFirst;
      const firstGate = new Promise((resolve) => {
        resolveFirst = resolve;
      });
      const order = [];

      const transport = async (req) => {
        if (req.url.endsWith("/widgets/slow")) {
          order.push("start-slow");
          await firstGate;
          order.push("end-slow");
          return {
            status: 200,
            headers: { "Content-Type": ["application/json"] },
            body: '"slow-result"',
          };
        }
        order.push("fast");
        resolveFirst();
        return {
          status: 200,
          headers: { "Content-Type": ["application/json"] },
          body: '"fast-result"',
        };
      };

      const [slowRes, fastRes] = await Promise.all([
        doc.callTool("_constructor", { id: "slow" }, { inputs: { OM_WIDGET_KEY: "k" }, transport }),
        doc.callTool("_constructor", { id: "fast" }, { inputs: { OM_WIDGET_KEY: "k" }, transport }),
      ]);

      assert.deepEqual(order, ["start-slow", "fast", "end-slow"]);
      assert.deepEqual(slowRes.content, [{ type: "text", text: '"slow-result"' }]);
      assert.deepEqual(fastRes.content, [{ type: "text", text: '"fast-result"' }]);
    } finally {
      doc.close();
    }
  });

  it("cancels a suspended callTool on AbortSignal and keeps the Runtime healthy", async () => {
    const { document: doc } = await compileOpenAPI(WIDGETS_YAML);
    try {
      const controller = new AbortController();
      const pendingCall = doc.callTool(
        "_constructor",
        { id: "hang" },
        {
          inputs: { OM_WIDGET_KEY: "k" },
          signal: controller.signal,
          transport: (_req, sig) =>
            new Promise((_resolve, reject) => {
              sig?.addEventListener("abort", () => reject(sig.reason), { once: true });
            }),
        },
      );

      setTimeout(() => controller.abort(new Error("cancelled by test")), 10);

      await assert.rejects(
        () => pendingCall,
        (err) => err instanceof Error && err.message === "cancelled by test",
      );

      // Runtime still works cleanly after cancellation.
      const ok = await doc.callTool(
        "_constructor",
        { id: "after" },
        {
          inputs: { OM_WIDGET_KEY: "k" },
          transport: () => ({
            status: 200,
            headers: { "Content-Type": ["application/json"] },
            body: '"recovered"',
          }),
        },
      );
      assert.deepEqual(ok.content, [{ type: "text", text: '"recovered"' }]);
    } finally {
      doc.close();
    }
  });

  it("fetchTransport and fetchStreamTransport disable redirects and preserve multi-value headers", async () => {
    let redirectedTargetHit = false;
    const server = http.createServer((req, res) => {
      if (req.url === "/redirect") {
        res.writeHead(302, {
          Location: "/final",
          "Set-Cookie": ["a=1", "b=2"],
        });
        res.end();
        return;
      }
      if (req.url === "/final") {
        redirectedTargetHit = true;
        res.writeHead(200);
        res.end("should not follow");
        return;
      }
      if (req.url === "/stream") {
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        res.write("data: one\n\n");
        setTimeout(() => {
          res.write("data: two\n\n");
          res.end();
        }, 15);
        return;
      }
      res.writeHead(404);
      res.end();
    });

    await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
    const { port } = server.address();
    const base = `http://127.0.0.1:${port}`;

    try {
      const resp = await fetchTransport({
        method: "GET",
        url: `${base}/redirect`,
        headers: {},
        body: null,
        stream: false,
      });
      assert.equal(resp.status, 302);
      assert.equal(redirectedTargetHit, false);
      assert.deepEqual(resp.headers.location, ["/final"]);
      assert.deepEqual(resp.headers["set-cookie"], ["a=1", "b=2"]);

      const stream = await fetchStreamTransport({
        method: "GET",
        url: `${base}/stream`,
        headers: { Accept: ["text/event-stream"] },
        body: null,
        stream: true,
      });
      assert.equal(stream.status, 200);
      let out = "";
      for await (const chunk of stream.chunks) {
        out += textDecoder.decode(chunk);
      }
      await stream.close();
      assert.equal(out, "data: one\n\ndata: two\n\n");
    } finally {
      await new Promise((resolve) => server.close(resolve));
    }
  });

  it("supports pre-compiled WebAssembly.Module with an explicit WasiHost", async () => {
    const wasmBytes = await readFile(WASM_PATH);
    const wasmModule = await WebAssembly.compile(wasmBytes);
    const wasi = new WASI({ version: "preview1" });

    const runtime = await createRuntime({
      wasm: wasmModule,
      wasi: {
        wasiImport: wasi.wasiImport,
        initialize: (instance) => wasi.initialize(instance),
      },
    });
    const { document: doc } = await compileOpenAPI(WIDGETS_YAML, { runtime });
    try {
      assert.equal(doc.title, "Widgets");
    } finally {
      doc.close();
    }
  });

  it("enforces Document.close() and Symbol.dispose lifecycle", async () => {
    const { document: doc } = await compileOpenAPI(WIDGETS_YAML);
    doc[Symbol.dispose]();
    // Double close is idempotent.
    doc.close();

    assert.throws(() => doc.toJSON(), OMError);
    assert.throws(() => doc.tools(), OMError);
    assert.throws(() => doc.tool("_constructor"), OMError);
    await assert.rejects(() => doc.callTool("_constructor"), OMError);
    await assert.rejects(() => doc.handleMCP(), OMError);
    await assert.rejects(() => doc.handleMCPStream(), OMError);
  });
});
