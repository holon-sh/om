# om

[![CI](https://github.com/holon-sh/om/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/om/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Go Reference](https://pkg.go.dev/badge/github.com/holon-sh/om.svg)](https://pkg.go.dev/github.com/holon-sh/om)
[![MIT License](https://img.shields.io/badge/license-MIT-green)](LICENSE)
[![Discord](https://img.shields.io/badge/Discord-join-5865F2?logo=discord&logoColor=white)](https://discord.gg/jXExyBdy)

<img src=".github/om.svg" width="100" alt="A Go gopher biting into an OpenAPI document">

----

`om` serves an OpenAPI document or a GraphQL API as an [MCP server](https://modelcontextprotocol.io/docs/learn/server-concepts), with one tool per API operation.

## Install

```sh
go install github.com/holon-sh/om/cmd/om@latest
```

## Example

Serve the [Frankfurter](https://frankfurter.dev) exchange rates API.

```sh
om serve https://api.frankfurter.dev/v2/openapi.json
```

```
MCP server listening at http://127.0.0.1:3000/mcp
```

Then add the server to an MCP client, such as Claude Code, and ask it for an exchange rate:

```sh
claude mcp add --transport http rates http://127.0.0.1:3000/mcp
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

The last one works when the API publishes an [API catalog](https://www.rfc-editor.org/rfc/rfc9727.html) or a [`service-desc` link](https://www.rfc-editor.org/rfc/rfc8631.html); failing those, `om` tries the [recommended](https://spec.openapis.org/oas/v3.1.1.html#openapi-description-structure) `openapi.json` and `openapi.yaml` under the URL.

A tool is named after its operation's `operationId`, or its method and path without one. An operation that accepts only OAuth 2.0 or OpenID Connect is skipped unless the security scheme names the authorization server's metadata, in `oauth2MetadataUrl` or `openIdConnectUrl`, at its well-known `https` URL.

### GraphQL

```graphql
# country.graphql
"""
A country by its ISO code.
"""
query Country("ISO 3166 code, such as BR." $code: ID!) {
  country(code: $code) { name capital currency }
}
```

```sh
om serve https://countries.trevorblades.com/graphql country.graphql
```

Each named query or mutation in the files becomes one tool, named after the operation, and a fragment defined in one file may be spread in another. The tool's input is the operation's variables. Its result is the response's `data`, with `errors` beside it when the result is partial. A query is marked read-only.

`om` reads the schema by introspection at startup.

```sh
OM_TOKEN=... om serve -bearer https://api.github.com/graphql operations/*.graphql
OM_X_API_KEY=... om serve -header X-Api-Key -schema schema.graphql https://api.example.com/graphql operations/*.graphql
```

### Large APIs

When an API's tools do not fit on one page of `tools/list` (256 KiB), `om serve` lists three tools in their place: `search` finds tools by the words in their names, titles and descriptions, `describe` returns their definitions, and `call` calls one. A client can still call any tool by its own name. `-search` lists the three tools for any API, and `-search=false` lists every tool.

## Library

```sh
go get github.com/holon-sh/om
```

Compile an OpenAPI document and serve it. Error checks are left out.

```go
data, err := os.ReadFile("openapi.json")
compiled, err := om.Compile(ctx, om.OpenAPI{Data: data})

lookup := func(_ context.Context, name string) (string, bool) { return os.LookupEnv(name) }
handler, err := compiled.Document.Handler(lookup, http.DefaultTransport)
http.Handle("/mcp", handler)
```

`compiled.Document` encodes to JSON, so you can compile once, store it, and serve it later.

A GraphQL API compiles the same way, from its schema and operations:

```go
query, err := os.ReadFile("country.graphql")
endpoint := "https://countries.trevorblades.com/graphql"
schema, err := om.Introspect(ctx, endpoint, nil, lookup, http.DefaultTransport)
compiled, err := om.Compile(ctx, om.GraphQL{
	Endpoint:   endpoint,
	Schema:     schema,
	Operations: map[string][]byte{"country.graphql": query},
})
```

See [pkg.go.dev](https://pkg.go.dev/github.com/holon-sh/om) for the reference.

## License

[MIT](LICENSE). The om gopher is based on the [Go gopher](https://go.dev/blog/gopher) by Renee French, licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
