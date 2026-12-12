import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import vm from "node:vm";
import { mcpRequest, widgets } from "./mcp.ts";

const app = `
import { compileOpenAPI } from "@holon-sh/om";
const { document } = await compileOpenAPI(spec);
export const called = await document.callTool("_constructor", { id: "abc" }, { inputs: { OM_X_WIDGET_KEY: "k" }, transport: () => new Response('"in process"') });
export default { fetch: (request) => document.handleMcp(request) };
`;

test("serves tools/list and in-process tool calls in a context like Holon's, with a fixed clock and no filesystem, network, timers or crypto", async () => {
  const context = vm.createContext({ console, Request, Response, ReadableStream, TextEncoder, TextDecoder, AbortController, AbortSignal });
  vm.runInContext(
    `const instant = 315532800000;
    globalThis.Date = new Proxy(Date, { get: (target, key) => (key === "now" ? () => instant : Reflect.get(target, key)) });
    let seed = 0;
    Math.random = () => (seed = (Math.imul(seed, 1103515245) + 12345) >>> 0) / 4294967296;`,
    context,
  );
  context.spec = widgets.toString();

  const entry = new URL("../dist/index.js", import.meta.url);
  const modules = new Map<string, vm.SourceTextModule>();
  const load = async (url: URL) => {
    let module = modules.get(url.href);
    if (!module) {
      module = new vm.SourceTextModule(await readFile(url, "utf8"), { identifier: url.href, context, importModuleDynamically: link as never });
      modules.set(url.href, module);
    }
    return module;
  };
  async function link(specifier: string, referrer: vm.Module): Promise<vm.Module> {
    if (specifier === "@holon-sh/om") return load(entry);
    if (!specifier.startsWith(".")) throw new Error(`${specifier} is unavailable in the sandbox`);
    const module = await load(new URL(specifier, referrer.identifier));
    if (module.status === "unlinked") await module.link(link);
    if (module.status === "linked") await module.evaluate();
    return module;
  }

  const main = new vm.SourceTextModule(app, { identifier: "file:///app.mjs", context, importModuleDynamically: link as never });
  await main.link(link);
  await main.evaluate();
  const { default: handler, called } = main.namespace as { default: { fetch(request: Request): Promise<Response> }; called: { content: unknown } };

  const response = await handler.fetch(mcpRequest("tools/list", {}));
  const { result } = (await response.json()) as { result: { tools: { name: string }[] } };
  assert.ok(result.tools.some((tool) => tool.name === "_constructor"));
  assert.equal(JSON.stringify(called.content), JSON.stringify([{ type: "text", text: '"in process"' }]));
});
