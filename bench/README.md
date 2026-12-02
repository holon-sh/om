# Benchmark

`bench/run.sh` measures how long a tool call takes through om and through the other MCP servers of OpenAPI documents whose repositories have at least a hundred stars, and redraws the chart in the [README](../README.md). It needs `go`, `node`, `npm` and `uv`.

```sh
bench/run.sh      # three runs of each server
```

Each server serves [Stripe's OpenAPI document](https://github.com/stripe/openapi/blob/636b54c4a1a214229659b4244caff49a31d2cb4b/openapi/spec3.json) with Stripe's API replaced by a local HTTPS stub, which answers every request with one small customer over HTTP/2. `bench` then calls the tool that retrieves a customer:

- 300 times from one caller, for the median time of a call, which the chart shows;
- from 32 callers for five seconds, for the calls a second.

A call the server refuses, or answers with a tool error, fails the run.

## Results

2 December 2026, Apple M5 Pro, the median and range of three runs:

| Server | A call | Calls a second |
| --- | --- | --- |
| holon-sh/om, at [#56](https://github.com/holon-sh/om/pull/56) | 0.21 ms (0.20 to 0.22) | 17,615 (16,970 to 17,991) |
| ivo-toby/mcp-openapi-server (`@ivotoby/openapi-mcp-server` 1.18.0) | 0.34 ms (0.33 to 0.35) | 8,790 (8,596 to 9,117) |
| PrefectHQ/fastmcp (`fastmcp` 4.2.6) | 1.4 ms (1.4 to 1.5) | 690 (574 to 782) |
| matthewhand/mcp-openapi-proxy (`mcp-openapi-proxy` 0.4.0) | 2.9 ms (2.7 to 3.4) | 364 (308 to 390) |
| awslabs/mcp (`awslabs.openapi-mcp-server` 1.1.9) | 781 ms (775 to 783) | 7 |

## What differs between the servers

- **Transport.** holon-sh/om and PrefectHQ/fastmcp are called over Streamable HTTP. The other three are called over stdio, which costs less: ivo-toby/mcp-openapi-server does not answer a `tools/call` on its HTTP request, awslabs/mcp serves only stdio, and matthewhand/mcp-openapi-proxy serves it by default.
- **Protocol.** om is called as an MCP 2026-07-28 client calls it, and the others as a 2025-06-18 client does.
- **Checks.** holon-sh/om and awslabs/mcp check a call's arguments and its result against the tool's schemas. ivo-toby/mcp-openapi-server checks neither.

The chart is of calls, where om is fastest. It is not the fastest to start or to list its tools: it compiles a validator for every tool when it starts, and its listing carries each tool's output schema.
