# Benchmark

`bench/run.sh` measures how long a tool call takes through om and through the other MCP servers of OpenAPI documents whose repositories have at least a hundred stars, and redraws the chart in the [README](../README.md). It needs `go`, `node`, `npm` and `uv`.

```sh
bench/run.sh      # three runs of each server
```

Each server serves [Stripe's OpenAPI document](https://github.com/stripe/openapi/blob/636b54c4a1a214229659b4244caff49a31d2cb4b/openapi/spec3.json) with Stripe's API replaced by a local HTTPS stub, which answers every request with one small customer over HTTP/2. `bench` then calls the tool that retrieves a customer:

- 300 times from one caller, for the median time of a call, which the chart shows;
- from 64 callers for five seconds, for the calls a second;
- meanwhile, the CPU time the server's processes spend, for the calls a second of CPU time;
- and the most memory the server held at once, from start to finish, which the kernel records when it exits, so that memory the system has since compressed or paged out still counts.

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

### CPU and memory

3 December 2026, Apple M5 Pro (after [#76](https://github.com/holon-sh/om/pull/76), [#78](https://github.com/holon-sh/om/pull/78) and [#81](https://github.com/holon-sh/om/pull/81)), the median and range of three alternating runs (awslabs/mcp from an earlier three-run set). Because the Node.js and Python servers run on a single thread, om is shown on one core (`GOMAXPROCS=1`) for an apples-to-apples comparison:

| Server | A call | Calls a second | Calls a second of CPU time | Most memory |
| --- | --- | --- | --- | --- |
| holon-sh/om (`GOMAXPROCS=1`) | 164 µs (163 to 172) | 14,653 (13,537 to 15,148) | 14,921 (13,898 to 15,332) | 152 MB (140 to 170) |
| ivo-toby/mcp-openapi-server | 239 µs (233 to 240) | 12,692 (12,607 to 13,461) | 10,684 (10,647 to 11,274) | 359 MB (354 to 361) |
| PrefectHQ/fastmcp | 1.02 ms (0.98 to 1.03) | 1,062 (1,048 to 1,171) | 1,062 (1,011 to 1,192) | 5.0 GB (4.9 to 5.1) |
| matthewhand/mcp-openapi-proxy | 1.90 ms (1.87 to 1.92) | 542 (539 to 547) | 1,120 (1,118 to 1,144) | 111 MB (111 to 111) |
| awslabs/mcp | 506 ms | 14 | 2 | 4.9 GB (4.5 to 5.4) |

With default `GOMAXPROCS` on all 15 cores, one om process scales to 31,016 calls a second (28,853 to 31,687) at 170 µs a call and 113 MB peak memory (113 to 115), whereas the Node.js and Python servers require multiple processes to use more than one core.

In a five-pair alternating check against `main` before #76/#78/#81 (`9b92f8b`), one-core peak memory fell from 187 MB (185 to 197) to 145 MB (138 to 145) while one-core CPU efficiency rose from 13,142 to 14,142 calls a second of CPU time; default all-core peak memory fell from 159 MB (154 to 165) to 113 MB (112 to 137), post-GC live retained heap fell from 39.3 MB to 6.3 MB, and startup from process spawn to the first `tools/list` answer fell from 787 ms (164 MB peak) to 673 ms (117 MB peak; 1,239 ms and 186 MB before [#72](https://github.com/holon-sh/om/pull/72)).

## What differs between the servers

- **Transport.** holon-sh/om and PrefectHQ/fastmcp are called over Streamable HTTP. The other three are called over stdio, which costs less: ivo-toby/mcp-openapi-server does not answer a `tools/call` on its HTTP request, awslabs/mcp serves only stdio, and matthewhand/mcp-openapi-proxy serves it by default.
- **Protocol.** om is called as an MCP 2026-07-28 client calls it, and the others as a 2025-06-18 client does.
- **Checks.** holon-sh/om and awslabs/mcp check a call's arguments and its result against the tool's schemas. ivo-toby/mcp-openapi-server checks neither.

The chart is of calls, where om is fastest. It is not the fastest to start or to list its tools: it checks every tool's schemas when it starts, and its listing carries each tool's output schema. On default settings its peak memory under load (113 MB) is within 2 MB of matthewhand/mcp-openapi-proxy (111 MB).
