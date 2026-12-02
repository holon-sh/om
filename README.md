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
  <img src=".github/benchmark-light.svg" alt="A bar chart of the median time of a tool call: holon-sh/om 169 µs, ivo-toby/mcp-openapi-server 247 µs, PrefectHQ/fastmcp 1.07 ms, matthewhand/mcp-openapi-proxy 2.16 ms, awslabs/mcp 538 ms.">
</picture>
</p>

<p align="center"><i>The median time of a tool call on Stripe's API, with the API answering locally. <a href="bench">How it is measured.</a></i></p>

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

## Docs

[Quickstart](https://om.holon.tools/docs/) · [OpenAPI](https://om.holon.tools/docs/openapi/) · [GraphQL](https://om.holon.tools/docs/graphql/) · [Credentials](https://om.holon.tools/docs/credentials/) · [Go library](https://om.holon.tools/docs/go/) · [Reference](https://om.holon.tools/docs/reference/)

## License

[MIT](LICENSE). The om gopher is based on the [Go gopher](https://go.dev/blog/gopher) by Renee French, licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
