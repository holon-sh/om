# Benchmark

`bench/run.sh` measures how long a tool call takes through om and through the other MCP servers of OpenAPI documents whose repositories have at least a hundred stars, and redraws the chart in the [README](../README.md). It needs `go`, `node`, `npm` and `uv`.

```sh
bench/run.sh      # three runs of each server
```

Each server serves [Stripe's OpenAPI document](https://github.com/stripe/openapi/blob/636b54c4a1a214229659b4244caff49a31d2cb4b/openapi/spec3.json) with Stripe's API replaced by a local HTTPS stub, which answers every request with one small customer over HTTP/2. `bench` then calls the tool that retrieves a customer:

- 300 times from one caller, for the median time of a call, which the chart shows;
- from 64 callers for five seconds, for the calls a second.

A call the server refuses, or answers with a tool error, fails the run.

## Results

2 December 2026, Apple M5 Pro, the median and range of three runs:

| Server | A call | Calls a second |
| --- | --- | --- |
| holon-sh/om, at [#56](https://github.com/holon-sh/om/pull/56) | 169 µs (169 to 173) | 30,308 (29,981 to 30,376) |
| ivo-toby/mcp-openapi-server (`@ivotoby/openapi-mcp-server` 1.18.0) | 247 µs (227 to 250) | 11,712 (10,953 to 11,863) |
| PrefectHQ/fastmcp (`fastmcp` 4.2.6) | 1.07 ms (1.02 to 1.13) | 1,029 (806 to 1,031) |
| matthewhand/mcp-openapi-proxy (`mcp-openapi-proxy` 0.4.0) | 2.16 ms (2.02 to 2.37) | 494 (350 to 497) |
| awslabs/mcp (`awslabs.openapi-mcp-server` 1.1.9) | 538 ms (534 to 541) | 14 |

## What differs between the servers

- **Transport.** holon-sh/om and PrefectHQ/fastmcp are called over Streamable HTTP. The other three are called over stdio, which costs less: ivo-toby/mcp-openapi-server does not answer a `tools/call` on its HTTP request, awslabs/mcp serves only stdio, and matthewhand/mcp-openapi-proxy serves it by default.
- **Protocol.** om is called as an MCP 2026-07-28 client calls it, and the others as a 2025-06-18 client does.
- **Checks.** holon-sh/om and awslabs/mcp check a call's arguments and its result against the tool's schemas. ivo-toby/mcp-openapi-server checks neither.

The chart is of calls, where om is fastest. It is not the fastest to start or to list its tools: it compiles a validator for every tool when it starts, and its listing carries each tool's output schema.
