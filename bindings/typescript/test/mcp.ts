import { readFile } from "node:fs/promises";

export const widgets = await readFile(new URL("../../../testdata/widgets.yaml", import.meta.url));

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
