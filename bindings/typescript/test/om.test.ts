import assert from "node:assert/strict";
import { test } from "node:test";
import { Document, OMError, compileGraphQL, compileOpenAPI, discover, introspect } from "@holon-sh/om";
import { mcpRequest, widgets } from "./mcp.ts";

const json = (body: string) => new Response(body, { headers: { "Content-Type": "application/json", Constructor: "a field named like an Object.prototype key" } });

const idle = () => new Promise<undefined>((resolve) => setImmediate(() => resolve(undefined)));

test("compiles OpenAPI, round-trips the model and calls a tool", async (t) => {
  const seen: Request[] = [];
  const transport = (request: Request) => {
    seen.push(request);
    return json('"widget-ok"');
  };

  const spec = widgets.toString().replace("paths:\n", "paths:\n  /trace: {trace: {responses: {'200': {description: ok}}}}\n");
  const { document, omitted } = await compileOpenAPI(`${spec}\n#${"x".repeat(512 * 1024)}\n`);
  assert.deepEqual(omitted, [{ operation: "TRACE /trace", reason: "HTTP method TRACE is unsupported" }]);
  const doc = await Document.fromJSON(document.toJSON(), { server: "https://override.example.test/api" });
  assert.equal(doc.title, "Widgets");
  assert.equal(doc.server, "https://override.example.test/api");
  assert.deepEqual(doc.inputs, [{ name: "OM_REGION", default: "us", choices: ["us", "eu"] }, { name: "OM_X_WIDGET_KEY" }]);
  assert.ok(doc.tools().tools.some((tool) => tool.name === "_constructor"));
  assert.equal(doc.tool("missing"), undefined);
  assert.throws(() => doc.tools("bad"), (error) => error instanceof OMError && error.code === -32602);

  const result = await doc.callTool("_constructor", { id: "abc" }, { inputs: { OM_X_WIDGET_KEY: "secret" }, transport });
  assert.deepEqual(result.content, [{ type: "text", text: '"widget-ok"' }]);
  assert.equal(seen[0]!.url, "https://override.example.test/api/widgets/abc");
  assert.equal(seen[0]!.headers.get("X-Widget-Key"), "secret");

  let cancelled = false;
  const endless = () => new Response(new ReadableStream({ pull: (controller) => controller.enqueue(new Uint8Array(1 << 16)), cancel: () => void (cancelled = true) }));
  assert.equal((await doc.callTool("_constructor", { id: "abc" }, { inputs: { OM_X_WIDGET_KEY: "secret" }, transport: endless })).isError, true);
  assert.ok(cancelled);

  t.mock.timers.enable({ apis: ["setTimeout"] });
  const fetch = t.mock.method(globalThis, "fetch", () => new Promise<Response>(() => {}));
  const stalledBody = (request: Request) =>
    new Response(new ReadableStream({ start: (body) => request.signal.addEventListener("abort", () => body.error(request.signal.reason)) }));
  for (const stalled of [undefined, stalledBody]) {
    const pending = doc.callTool("_constructor", { id: "abc" }, { inputs: { OM_X_WIDGET_KEY: "secret" }, transport: stalled });
    await idle();
    t.mock.timers.tick(60_000);
    assert.match(JSON.stringify((await pending).content), /in time/);
  }
  assert.equal((fetch.mock.calls[0]!.arguments[0] as Request).redirect, "manual");

  for (const [code, message] of [["UND_ERR_CONNECT_TIMEOUT", /in time/], ["ECONNREFUSED", /Could not complete the upstream request\./]] as const) {
    const result = await doc.callTool("_constructor", { id: "abc" }, {
      inputs: { OM_X_WIDGET_KEY: "secret" },
      transport: () => { throw new TypeError("fetch failed", { cause: { code } }); },
    });
    assert.match(JSON.stringify(result.content), message, code);
  }

  doc.close();
  assert.throws(() => doc.tools(), OMError);
});

test("answers MCP requests through handleMcp with the handler's status", async () => {
  const doc = (await compileOpenAPI(widgets)).document;
  const call = (name: string) =>
    doc.handleMcp(mcpRequest("tools/call", { name: "_constructor", arguments: { id: "abc" } }, name), {
      inputs: { OM_X_WIDGET_KEY: "secret" },
      transport: () => json('"mcp-ok"'),
    });
  const { result } = (await (await call("_constructor")).json()) as { result: { content: unknown } };
  assert.deepEqual(result.content, [{ type: "text", text: '"mcp-ok"' }]);
  assert.equal((await call("other")).status, 400);

  const listed = (await (await doc.handleMcp(mcpRequest("tools/list", {}), { search: true })).json()) as { result: { tools: { name: string }[] } };
  assert.deepEqual(listed.result.tools.map((tool) => tool.name), ["call", "describe", "search"]);
});

test("introspects, compiles and calls GraphQL", async () => {
  const schema = JSON.stringify({
    data: {
      __schema: {
        queryType: { name: "Query" },
        types: [
          { kind: "OBJECT", name: "Query", fields: [{ name: "hello", args: [], type: { kind: "SCALAR", name: "String" } }] },
          { kind: "SCALAR", name: "String" },
        ],
      },
    },
  });
  const authorization: (string | null)[] = [];
  const transport = async (request: Request) => {
    authorization.push(request.headers.get("Authorization"));
    return json((await request.text()).includes("__schema") ? schema : '{"data":{"hello":"hi"}}');
  };

  const introspected = await introspect("https://api.example.test/graphql", { credential: { kind: "bearer" }, inputs: { OM_TOKEN: "tok" }, transport });
  const { document } = await compileGraphQL("https://api.example.test/graphql", introspected, { "hello.graphql": "query Hello { hello }" }, { credential: { kind: "bearer" } });
  const result = await document.callTool("Hello", {}, { inputs: { OM_TOKEN: "tok" }, transport });
  assert.deepEqual([...new Set(authorization)], ["Bearer tok"]);
  assert.deepEqual(result.structuredContent, { data: { hello: "hi" } });
});

test("discovers an API's OpenAPI description", async () => {
  const transport = (request: Request) => {
    if (request.url === "https://api.example.test/") return new Response(null, { headers: { Link: '</openapi.yaml>; rel="service-desc"' } });
    if (request.url === "https://api.example.test/openapi.yaml") return new Response(null, { status: 301, headers: { Location: "/v2/openapi.yaml" } });
    if (request.url === "https://api.example.test/v2/openapi.yaml") return new Response(widgets, { headers: { "Content-Type": "application/openapi+yaml" } });
    return new Response(null, { status: 404 });
  };
  const found = await discover.offers("https://api.example.test", { transport });
  assert.deepEqual(found.map((offer) => offer.url), ["https://api.example.test/v2/openapi.yaml"]);
  const { data, url } = await discover.get("https://api.example.test/openapi.yaml", { transport });
  assert.deepEqual(Buffer.from(data), widgets);
  assert.equal(url, "https://api.example.test/v2/openapi.yaml");
});

test("fetches external references only through a given transport", async (t) => {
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
  const fetchMock = t.mock.method(globalThis, "fetch", async (request: Request) =>
    request.url === "https://api.example.test/schemas/params.yaml"
      ? new Response("id: {name: id, in: path, required: true, schema: {type: integer}}\n")
      : new Response(null, { status: 404 }),
  );

  await assert.rejects(compileOpenAPI(spec), /no transport/);
  assert.equal(fetchMock.mock.callCount(), 0);
  const { document } = await compileOpenAPI(spec, { transport: fetch });
  assert.equal((document.tool("getPet")!.inputSchema as { properties: { id: { type: string } } }).properties.id.type, "integer");
});

const eventsSpec = JSON.stringify({
  openapi: "3.2.0",
  info: { title: "Events", version: "1" },
  servers: [{ url: "https://events.example.test" }],
  paths: {
    "/ping": { get: { operationId: "ping", responses: { 200: { description: "ok" } } } },
    "/updates": {
      get: {
        operationId: "updates",
        responses: {
          200: {
            description: "stream",
            content: {
              "text/event-stream": {
                itemSchema: { type: "object", properties: { data: { contentMediaType: "application/json", contentSchema: { type: "object" } } } },
              },
            },
          },
        },
      },
    },
  },
});

function upstream(events: string[], end = false) {
  const state = { cancelled: false };
  const transport = () => {
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        for (const event of events) controller.enqueue(new TextEncoder().encode(event));
        if (end) controller.close();
      },
      cancel() {
        state.cancelled = true;
      },
    });
    return new Response(body, { headers: { "Content-Type": "text/event-stream" } });
  };
  return { state, transport };
}

async function readUntil(response: Response, done: (text: string) => boolean, clock: { tick(ms: number): void }): Promise<string> {
  const reader = response.body!.getReader();
  const decoder = new TextDecoder();
  let text = "";
  while (!done(text)) {
    const read = reader.read();
    let chunk;
    while (!(chunk = await Promise.race([read, idle()]))) clock.tick(1000);
    if (chunk.done) break;
    text += decoder.decode(chunk.value, { stream: true });
  }
  await reader.cancel();
  return text;
}

test("streams events/stream through handleMcp until the API or the client ends it", { timeout: 10_000 }, async (t) => {
  const doc = (await compileOpenAPI(eventsSpec)).document;
  const event = 'id: 1\ndata: {"v":"ev1"}\n\n';
  const request = (signal?: AbortSignal) => mcpRequest("events/stream", { name: "updates", arguments: {} }, "updates", signal);
  t.mock.timers.enable({ apis: ["setTimeout", "Date"], now: Date.now() });

  const quiet = upstream([event]);
  const response = await doc.handleMcp(request(), { transport: quiet.transport });
  assert.equal(response.headers.get("Content-Type"), "text/event-stream");
  assert.match(await readUntil(response, (text) => text.includes("notifications/events/heartbeat"), t.mock.timers), /ev1/);
  assert.ok(quiet.state.cancelled);

  let upstreamSignal: AbortSignal | undefined;
  const controller = new AbortController();
  const opening = doc.handleMcp(request(controller.signal), {
    transport: (request) => {
      upstreamSignal = request.signal;
      return new Promise<Response>(() => {});
    },
  });
  await idle();
  controller.abort();
  await assert.rejects(opening, { name: "AbortError" });
  assert.ok(upstreamSignal!.aborted);

  const ended = upstream([event], true);
  assert.match(await (await doc.handleMcp(request(), { transport: ended.transport })).text(), /"resultType":"complete"/);
});

test("answers events/poll through handleMcp once the API is quiet", { timeout: 10_000 }, async (t) => {
  const doc = (await compileOpenAPI(eventsSpec)).document;
  t.mock.timers.enable({ apis: ["setTimeout", "Date"], now: Date.now() });
  const { transport } = upstream(['id: 1\ndata: {"v":"ev1"}\n\n']);
  const polling = doc.handleMcp(mcpRequest("events/poll", { name: "updates", arguments: {}, cursor: "1000:0" }, "updates"), { transport });
  let response;
  while (!(response = await Promise.race([polling, idle()]))) t.mock.timers.tick(1000);
  const { result } = await response.json();
  assert.deepEqual(
    result.events.map((event: { data: unknown }) => event.data),
    [{ data: '{"v":"ev1"}', id: "1" }],
  );
});
