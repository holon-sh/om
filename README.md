# om

[![CI](https://github.com/holon-sh/om/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/om/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Go Reference](https://pkg.go.dev/badge/github.com/holon-sh/om.svg)](https://pkg.go.dev/github.com/holon-sh/om)
[![MIT License](https://img.shields.io/badge/license-MIT-green)](LICENSE)
[![Discord](https://img.shields.io/badge/Discord-join-5865F2?logo=discord&logoColor=white)](https://discord.gg/jXExyBdy)

<img src=".github/om.svg" width="100" alt="A Go gopher biting into an OpenAPI document">

----

`om` serves an OpenAPI document as an [MCP server](https://modelcontextprotocol.io/docs/learn/server-concepts), with one tool per API operation.

## Install

```sh
go install github.com/holon-sh/om/cmd/om@latest
```

## Usage

```sh
om serve https://example.com/openapi.yaml
```

`om serve https://api.example.com` works too when the API publishes an [API catalog](https://www.rfc-editor.org/rfc/rfc9727.html) or a [`service-desc` link](https://www.rfc-editor.org/rfc/rfc8631.html); failing those, it tries the [recommended](https://spec.openapis.org/oas/v3.1.1.html#openapi-description-structure) `openapi.json` and `openapi.yaml` under the URL.

The server listens at `http://127.0.0.1:3000/mcp`; set `HOST` and `PORT` to change that. `om serve` lists any operations it skipped and the environment variables that hold your API credentials. Server variables default to the document's values; override one with `OM_` and its name in upper case.

The server has no authentication of its own. Put it behind one before exposing it beyond localhost.

## Embed

Compile a document once, store the model, and serve it wherever you need it:

```go
target, err := discover.ParseTarget("https://api.example.com")
offers := discover.Offers(ctx, http.DefaultTransport, target) // every OpenAPI description it publishes
data, at, err := discover.Get(ctx, http.DefaultTransport, offers[0].URL)
compiled, err := om.Compile(ctx, om.OpenAPI{Data: data, Location: at.URL()})
model, err := json.Marshal(compiled.Document)

var served om.Document
err = json.Unmarshal(model, &served)
handler, err := served.Handler(func(_ context.Context, name string) (string, bool) { return os.LookupEnv(name) }, http.DefaultTransport)
http.Handle("/mcp", handler)
```

## License

[MIT](LICENSE). The om gopher is based on the [Go gopher](https://go.dev/blog/gopher) by Renee French, licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
