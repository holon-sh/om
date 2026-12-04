<p align="center"><img src=".github/om.svg" width="96" alt="A Go gopher biting into an OpenAPI document"></p>

<h1 align="center">om</h1>

<p align="center"><code>om</code> serves a REST/GraphQL API as an <a href="https://modelcontextprotocol.io/docs/learn/server-concepts">MCP server</a>.</p>

<p align="center">
<a href="https://github.com/holon-sh/om/actions/workflows/ci.yml"><img src="https://github.com/holon-sh/om/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
<a href="https://pkg.go.dev/github.com/holon-sh/om"><img src="https://pkg.go.dev/badge/github.com/holon-sh/om.svg" alt="Go Reference"></a>
<a href="https://go.dev/doc/install"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go" alt="Go 1.27+"></a>
<a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="MIT License"></a>
</p>

<p align="center"><a href="https://om.holon.tools">Try it in your browser</a> · <a href="https://om.holon.tools/docs/">Docs</a> · <a href="https://pkg.go.dev/github.com/holon-sh/om">Go reference</a></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/flow-dark.gif">
  <img src=".github/flow-light.gif" alt="Claude calls Wikipedia's page summary tool over MCP on om, which serves Wikipedia's own OpenAPI document; om sends GET /api/rest_v1/page/summary/Earth to en.wikipedia.org, gets 200 with the summary, and Claude answers that Earth is the third planet from the Sun.">
</picture>

<p align="center">
<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-dark.svg">
  <img src=".github/benchmark-light.svg" alt="A bar chart of the median time of a tool call: holon-sh/om 164 µs, ivo-toby/mcp-openapi-server 239 µs, PrefectHQ/fastmcp 1.02 ms, matthewhand/mcp-openapi-proxy 1.90 ms, awslabs/mcp 506 ms.">
</picture>
</p>

<p align="center"><i>The median time of a tool call on Stripe's API. <a href="#benchmarks">All benchmarks</a> · <a href="bench">How it is measured.</a></i></p>

## Install

On macOS or Linux:

```sh
curl -LsSf https://om.holon.tools/install.sh | sh
```

With Go 1.27+:

```sh
go install github.com/holon-sh/om/cmd/om@latest
```

## Quickstart

```sh
om serve 'https://en.wikipedia.org/api/rest_v1/?spec'
```

Add the server to your agent, such as Claude Code, and ask it what Wikipedia says about Earth:

```sh
claude mcp add --transport http wikipedia http://127.0.0.1:3000/mcp
```

## Usage

```
om serve [-search[=false]] <OpenAPI path, or HTTPS URL of an OpenAPI document or an API>
om serve [-search[=false]] [-schema <file>] [-bearer | -header <name>] <GraphQL endpoint> <operations file>...
```

### OpenAPI

```sh
om serve openapi.yaml
om serve https://example.com/openapi.yaml
om serve https://api.example.com
```

### GraphQL

```sh
om serve https://sourcegraph.com/.api/graphql sourcegraph.graphql
```

### Event streams

A GET whose response is `text/event-stream` is served as an event type of the [MCP Events extension](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415), delivered by push. A client that reconnects resumes from its cursor, which om sends to the API as `Last-Event-ID`.

A GraphQL subscription is served as an event type, whose stream om opens at the API's endpoint over [GraphQL over SSE](https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md).

### Large APIs

An API too large for one page of `tools/list` is served as three tools, `search`, `describe` and `call`, so an agent loads only the tools it needs. This is inspired by [RAG-MCP](https://arxiv.org/abs/2505.03275), [MCP-Zero](https://arxiv.org/abs/2506.01056), and [Claude tool search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) to minimize context bloat.

## Go library

```go
compiled, err := om.Compile(ctx, om.OpenAPI{Data: data})
handler, err := compiled.Document.Handler(lookup, http.DefaultTransport)
http.Handle("/mcp", handler)
```

## Benchmarks

Measured on [Stripe's OpenAPI document](https://github.com/stripe/openapi/blob/636b54c4a1a214229659b4244caff49a31d2cb4b/openapi/spec3.json) with the API answering locally. [Full tables and methodology.](bench)

<table>
<tr>
<td width="50%" valign="top">

**Throughput**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-concurrency-dark.svg">
  <img src=".github/benchmark-concurrency-light.svg" alt="Tool calls a second from 64 callers at once: holon-sh/om 31,016/s, ivo-toby/mcp-openapi-server 12,692/s, PrefectHQ/fastmcp 1,062/s, matthewhand/mcp-openapi-proxy 542/s, awslabs/mcp 14/s.">
</picture>

*Tool calls a second from 64 callers at once. More is better.*

</td>
<td width="50%" valign="top">

**Context size**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-context-dark.svg">
  <img src=".github/benchmark-context-light.svg" alt="Context tokens to list Stripe's tools: holon-sh/om 291 tokens, matthewhand/mcp-openapi-proxy 90.9k tokens, ivo-toby/mcp-openapi-server 463k tokens, PrefectHQ/fastmcp 87.5M tokens, awslabs/mcp 87.9M tokens.">
</picture>

*Tokens an agent reads to see Stripe's 610 tools, by OpenAI's [o200k_base encoding](https://github.com/openai/tiktoken).*

</td>
</tr>
<tr>
<td width="50%" valign="top">

**CPU efficiency**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-cpu-bars-dark.svg">
  <img src=".github/benchmark-cpu-bars-light.svg" alt="Tool calls a second of CPU time on one core: holon-sh/om 14,921 calls/CPU-sec, ivo-toby/mcp-openapi-server 10,684 calls/CPU-sec, matthewhand/mcp-openapi-proxy 1,120 calls/CPU-sec, PrefectHQ/fastmcp 1,062 calls/CPU-sec, awslabs/mcp 2 calls/CPU-sec.">
</picture>

*Tool calls a second of CPU time on one core. More is better.*

</td>
<td width="50%" valign="top">

**CPU cores for 10,000 calls/s**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-cpu-dark.svg">
  <img src=".github/benchmark-cpu-light.svg" alt="CPU cores needed to sustain 10,000 calls a second: holon-sh/om 0.67 cores, ivo-toby/mcp-openapi-server 0.94 cores, matthewhand/mcp-openapi-proxy 8.9 cores, PrefectHQ/fastmcp 9.4 cores, awslabs/mcp 5,000 cores.">
</picture>

*1 square = 1 CPU core needed continuously to sustain 10,000 calls/s.*

</td>
</tr>
<tr>
<td width="50%" valign="top">

**Peak memory**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-memory-bars-dark.svg">
  <img src=".github/benchmark-memory-bars-light.svg" alt="Peak resident memory: matthewhand/mcp-openapi-proxy 111 MB, holon-sh/om 152 MB, ivo-toby/mcp-openapi-server 359 MB, awslabs/mcp 4.91 GB, PrefectHQ/fastmcp 4.98 GB.">
</picture>

*Peak resident memory on Stripe's document.*

</td>
<td width="50%" valign="top">

**Peak memory**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-memory-dark.svg">
  <img src=".github/benchmark-memory-light.svg" alt="Peak resident memory: matthewhand/mcp-openapi-proxy 111 MB, holon-sh/om 152 MB, ivo-toby/mcp-openapi-server 359 MB, awslabs/mcp 4.91 GB, PrefectHQ/fastmcp 4.98 GB.">
</picture>

*1 square = 128 MB of peak RAM.*

</td>
</tr>
<tr>
<td width="50%" valign="top">

**Startup time**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/benchmark-startup-dark.svg">
  <img src=".github/benchmark-startup-light.svg" alt="Time to start on Stripe's document and list its tools: ivo-toby/mcp-openapi-server 199 ms, holon-sh/om 673 ms, matthewhand/mcp-openapi-proxy 686 ms, PrefectHQ/fastmcp 27.8 s, awslabs/mcp 37.5 s.">
</picture>

*Time to start on Stripe's document and list its tools.*

</td>
<td width="50%" valign="top"></td>
</tr>
</table>

## Docs

[Quickstart](https://om.holon.tools/docs/) · [OpenAPI](https://om.holon.tools/docs/openapi/) · [GraphQL](https://om.holon.tools/docs/graphql/) · [Credentials](https://om.holon.tools/docs/credentials/) · [Go library](https://om.holon.tools/docs/go/) · [Reference](https://om.holon.tools/docs/reference/)

## License

[MIT](LICENSE). The om gopher is based on the [Go gopher](https://go.dev/blog/gopher) by Renee French, licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
