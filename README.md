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

Serve the US National Weather Service's API. `OM_USERAGENT` is the `User-Agent` header it asks clients to send.

```sh
OM_USERAGENT=om-demo om serve https://api.weather.gov/openapi.json
```

```
Skipped GET /zones/{type}: more than one parameter or request body maps to the tool argument "type"
MCP server listening at http://127.0.0.1:3000/mcp
```

Then add the server to an MCP client, such as Claude Code, and ask it for the weather:

```sh
claude mcp add --transport http weather http://127.0.0.1:3000/mcp
```

## Usage

```
om serve <OpenAPI path, or HTTPS URL of an OpenAPI document or an API>
om serve [-schema <file>] [-bearer | -header <name>] <GraphQL endpoint> <operations file>...
```

`om serve` lists the operations it skipped and the environment variables it has no value for that hold your credentials. It exits with 2 when the arguments are wrong and 1 when anything else fails.

The server has no authentication of its own. Put it behind one before exposing it beyond localhost.

### Environment

| Variable | |
|---|---|
| `HOST`, `PORT` | the address to listen on, `127.0.0.1` and `3000` by default |
| `OM_<SCHEME>` | an OpenAPI security scheme's API key or token |
| `OM_<SCHEME>_USERNAME`, `OM_<SCHEME>_PASSWORD` | an OpenAPI basic authentication scheme's credentials |
| `OM_<VARIABLE>` | an OpenAPI server variable, the document's default unless set |
| `OM_TOKEN` | the GraphQL token `-bearer` sends |
| `OM_<HEADER>` | the GraphQL credential `-header` sends |

A name is the document's or the header's in upper case, with `_` for every character that is not a letter or a digit: `-header X-Api-Key` sends `OM_X_API_KEY`.

### OpenAPI

```sh
om serve openapi.yaml
om serve https://example.com/openapi.yaml
om serve https://api.example.com
```

The last one works when the API publishes an [API catalog](https://www.rfc-editor.org/rfc/rfc9727.html) or a [`service-desc` link](https://www.rfc-editor.org/rfc/rfc8631.html); failing those, `om` tries the [recommended](https://spec.openapis.org/oas/v3.1.1.html#openapi-description-structure) `openapi.json` and `openapi.yaml` under the URL.

A tool is named after its operation's `operationId`, or its method and path without one, such as `get_widgets`. An operation that accepts only OAuth 2.0 or OpenID Connect is skipped unless the security scheme names the authorization server's metadata, in `oauth2MetadataUrl` or `openIdConnectUrl`, at its well-known `https` URL.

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

Each named query or mutation in the files becomes one tool, named after the operation, and a fragment defined in one file may be spread in another. The tool's input is the operation's variables. Its result is the response's `data`, with `errors` beside it when the result is partial. A query is marked read-only. Subscriptions, and operations that do not validate against the schema, are skipped.

`om` reads the schema by introspection at startup, sending the credential its tools will send. `-schema` names a file of SDL or an introspection result to read instead. Without `-bearer` or `-header`, `om` sends no credential.

```sh
OM_TOKEN=... om serve -bearer https://api.github.com/graphql operations/*.graphql
OM_X_API_KEY=... om serve -header X-Api-Key -schema schema.graphql https://api.example.com/graphql operations/*.graphql
```

## Library

Compile a document once, store the model, and serve it wherever you need it. [pkg.go.dev](https://pkg.go.dev/github.com/holon-sh/om) has the reference.

```sh
go get github.com/holon-sh/om
```

```go
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"

	"github.com/holon-sh/om"
	"github.com/holon-sh/om/discover"
)

func main() {
	model, err := compile(context.Background(), "https://api.weather.gov/openapi.json")
	if err != nil {
		log.Fatal(err)
	}
	handler, err := serve(model)
	if err != nil {
		log.Fatal(err)
	}
	http.Handle("/mcp", handler)
	log.Fatal(http.ListenAndServe("127.0.0.1:3000", nil))
}

// compile turns the OpenAPI document at url into a model, which is JSON to store.
func compile(ctx context.Context, url string) ([]byte, error) {
	target, err := discover.ParseTarget(url)
	if err != nil {
		return nil, err
	}
	data, at, err := discover.Get(ctx, http.DefaultTransport, target)
	if err != nil {
		return nil, err
	}
	compiled, err := om.Compile(ctx, om.OpenAPI{Data: data, Location: at.URL()})
	if err != nil {
		return nil, err
	}
	for _, omission := range compiled.Omitted {
		log.Println("skipped", omission)
	}
	return json.Marshal(compiled.Document)
}

// serve turns a stored model into an MCP handler.
func serve(model []byte) (http.Handler, error) {
	var document om.Document
	if err := json.Unmarshal(model, &document); err != nil {
		return nil, err
	}
	return document.Handler(lookup, http.DefaultTransport)
}

// lookup supplies a credential or server variable by name, such as OM_USERAGENT.
func lookup(_ context.Context, name string) (string, bool) { return os.LookupEnv(name) }
```

`discover.Offers` finds the OpenAPI descriptions an API publishes when you have only the API's URL. It may find none.

The handler serves [MCP 2026-07-28](https://modelcontextprotocol.io/specification/2026-07-28/server/tools) alone. For clients of earlier versions, put [`WithLegacyClients`](https://pkg.go.dev/github.com/holon-sh/mcp-bridge/http#WithLegacyClients) around it, as [`om serve`](cmd/om/main.go) does.

A GraphQL API compiles the same way, from its schema and operations:

```go
schema, err := om.Introspect(ctx, "https://api.github.com/graphql", om.BearerToken{}, lookup, http.DefaultTransport) // or SDL
compiled, err := om.Compile(ctx, om.GraphQL{
	Endpoint:   "https://api.github.com/graphql",
	Schema:     schema,
	Operations: map[string][]byte{"viewer.graphql": viewer},
	Credential: om.BearerToken{},
})
```

## License

[MIT](LICENSE). The om gopher is based on the [Go gopher](https://go.dev/blog/gopher) by Renee French, licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
