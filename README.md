<p align="center"><img src=".github/om.svg" width="96" alt="A Go gopher biting into an OpenAPI document"></p>

<h1 align="center">om</h1>

<p align="center"><code>om</code> serves a REST/GraphQL API as an MCP server.</p>

<p align="center">
<a href="https://om.holon.tools"><img src="https://img.shields.io/badge/try_it-om.holon.tools-171717" alt="Try it at om.holon.tools"></a>
<a href="https://github.com/holon-sh/om/actions/workflows/ci.yml"><img src="https://github.com/holon-sh/om/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
<a href="https://pkg.go.dev/github.com/holon-sh/om"><img src="https://pkg.go.dev/badge/github.com/holon-sh/om.svg" alt="Go Reference"></a>
<a href="https://go.dev/doc/install"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go" alt="Go 1.27+"></a>
<a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="MIT License"></a>
</p>

<p align="center"><a href="https://om.holon.tools">Try it in your browser</a> · <a href="https://om.holon.tools/docs/">Docs</a> · <a href="https://pkg.go.dev/github.com/holon-sh/om">Go reference</a></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/demo-dark.gif">
  <img src=".github/demo-light.gif" alt="Claude, Codex and Cursor each ask what Wikipedia says about Earth, call getSummary on the wikipedia server om serves, and answer from its summary.">
</picture>

## Quickstart

```sh
go install github.com/holon-sh/om/cmd/om@latest
om serve https://om.holon.tools/examples/wikipedia.yaml
```

Add the server to your agent, such as Claude Code:

```sh
claude mcp add --transport http wikipedia http://127.0.0.1:3000/mcp
```

Then ask it what Wikipedia says about Earth.

## Usage

```
om serve [-search[=false]] <OpenAPI path, or HTTPS URL of an OpenAPI document or an API>
om serve [-search[=false]] [-schema <file>] [-bearer | -header <name>] <GraphQL endpoint> <operations file>...
```

Each OpenAPI operation becomes a tool. For GraphQL, you write the operations, and each one becomes a tool, such as [`sourcegraph.graphql`](https://om.holon.tools/examples/sourcegraph.graphql). When an API's tools don't fit on one page of `tools/list`, `om serve` lists `search`, `describe` and `call` in their place.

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
