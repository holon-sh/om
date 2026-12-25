import { readFile } from "node:fs/promises";

const testdata = (name: string) => readFile(new URL(`../../../testdata/${name}`, import.meta.url));

export const widgets = await testdata("widgets.yaml");
export const events = await testdata("events.yaml");

const protocol = "2026-07-28";

export function mcpRequest(method: string, params: Record<string, unknown>, name?: string, signal?: AbortSignal): Request {
  return new Request("http://localhost/mcp", {
    method: "POST",
    signal,
    headers: {
      "Content-Type": "application/json",
      Accept: "application/json, text/event-stream",
      "MCP-Protocol-Version": protocol,
      "Mcp-Method": method,
      ...(name && { "Mcp-Name": name }),
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: 1,
      method,
      params: { _meta: { "io.modelcontextprotocol/protocolVersion": protocol, "io.modelcontextprotocol/clientCapabilities": {} }, ...params },
    }),
  });
}
