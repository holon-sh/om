package om

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/graphql"
	"github.com/holon-sh/om/internal/openapi"
)

// Source is what om compiles: an [OpenAPI] document, or a [GraphQL] API and its trusted documents.
type Source interface {
	draft(ctx context.Context) (core.Draft, protocol, error)
}

// OpenAPI is an OpenAPI 3.0, 3.1 or 3.2 document. Its first server is the Document's server, and its security schemes
// are the credentials each operation sends.
//
// A GET whose 2xx response is a text/event-stream is an event type, named as the operation's tool would be, whose
// input is the operation's parameters and whose payload is one event as OpenAPI 3.2 [describes a server-sent event]:
// an object of its data, event and id, which the response's itemSchema is the schema of. It is a tool as well only
// when a 2xx response has other content a tool call can return.
//
// [describes a server-sent event]: https://spec.openapis.org/oas/v3.2.0.html#special-considerations-for-server-sent-events
type OpenAPI struct {
	// Data is the document, as JSON or YAML.
	Data []byte
	// Location is where Data came from: an HTTPS URL, a file URL, or nil when unknown. It resolves a relative server
	// URL and the relative references of Data, and only a document at a file URL may reference a file.
	Location *url.URL
	// Transport fetches the documents Data references by HTTPS URL, as [discover.Get] fetches a document. It is nil to
	// fetch none. The documents of one description are read within 32 MiB and 30 seconds in all.
	//
	// [discover.Get]: https://pkg.go.dev/github.com/holon-sh/om/discover#Get
	Transport http.RoundTripper
}

// GraphQL is a GraphQL API and the trusted documents that choose its tools: each named query or mutation becomes one
// tool, named after the operation, whose input is its variables and whose result is its response's data and errors.
// A GraphQL schema names neither the API's endpoint nor how it authenticates, so GraphQL carries both.
type GraphQL struct {
	// Endpoint is the URL om sends every operation to, as a GraphQL over HTTP POST: https, with a host, and without
	// credentials, a query or a fragment. It is the Document's server.
	Endpoint string
	// Schema is the API's schema: SDL, or the JSON of an introspection result, which [Introspect] fetches.
	Schema []byte
	// Operations are the trusted documents by file name: executable GraphQL documents whose named operations become
	// tools. A fragment defined in one may be spread in another.
	Operations map[string][]byte
	// Credential is what every operation sends to authenticate. It is nil for an API that needs none.
	Credential Credential
	// Subscriptions is how the API delivers a subscription's events. Each named subscription then becomes an event
	// type, named after the operation, whose input is its variables and whose payload is one execution result. It is
	// nil when the API delivers none, or in a way om does not read: subscriptions are then left out, each with that
	// reason.
	Subscriptions SubscriptionTransport
}

// SubscriptionTransport is how a GraphQL API delivers the events of a subscription: [GraphQLOverSSE]. The GraphQL
// specification leaves it open, as "[delivery agnostic]", and GraphQL over HTTP leaves subscriptions [out of scope],
// so like the endpoint and the credential it is a fact about the API that no schema states.
//
// [delivery agnostic]: https://spec.graphql.org/September2025/#sec-Subscription
// [out of scope]: https://graphql.github.io/graphql-over-http/draft/
type SubscriptionTransport interface {
	subscriptions()
}

// GraphQLOverSSE is the [GraphQL over SSE] RFC of the GraphQL over HTTP working group, in its distinct connections
// mode: each subscription is one POST to the endpoint, which the API answers with a text/event-stream of execution
// results. The RFC defines no way to resume a stream, so these event types have no cursor, and a client that
// reconnects starts from now.
//
// [GraphQL over SSE]: https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md
type GraphQLOverSSE struct{}

func (GraphQLOverSSE) subscriptions() {}

// Credential is how a GraphQL API authenticates every request: a [BearerToken] or an [APIKeyHeader]. om names the
// input that holds the secret, as it does for an OpenAPI security scheme, and the host supplies its value.
type Credential interface {
	security() (core.Credential, core.Need, error)
}

// BearerToken sends the input OM_TOKEN as an [RFC 6750 §2.1] bearer token. The token is one the host stores, such as
// an API key or a personal access token. A GraphQL schema names no OAuth issuer, and a GraphQL endpoint rarely answers
// with an [RFC 9728] challenge that would, so a GraphQL source declares no OAuth authorization.
//
// [RFC 6750 §2.1]: https://www.rfc-editor.org/rfc/rfc6750.html#section-2.1
// [RFC 9728]: https://www.rfc-editor.org/rfc/rfc9728.html
type BearerToken struct{}

// APIKeyHeader sends an input as the header Name: OM_X_API_KEY for X-Api-Key. Name may be Authorization, for APIs
// that take a key there without the Bearer scheme.
type APIKeyHeader struct {
	Name string
}

func (BearerToken) security() (core.Credential, core.Need, error) {
	token := core.Need{Input: core.Input{Name: "OM_TOKEN"}}
	return core.Bearer{Input: token.Name}, token, nil
}

func (k APIKeyHeader) security() (core.Credential, core.Need, error) {
	if !core.SendableHeader(k.Name) {
		return nil, core.Need{}, fmt.Errorf("header %q cannot carry a credential", k.Name)
	}
	key := core.Need{Input: core.Input{Name: core.EnvName(k.Name)}}
	return core.APIKey{In: core.Header, Name: k.Name, Input: key.Name}, key, nil
}

// securityOf is what every operation sends for credential, and the input that holds its secret.
func securityOf(credential Credential) (core.Security, []core.Need, error) {
	if credential == nil {
		return nil, nil, nil
	}
	sent, need, err := credential.security()
	if err != nil {
		return nil, nil, err
	}
	return core.Security{sent}, []core.Need{need}, nil
}

func (o OpenAPI) draft(ctx context.Context) (core.Draft, protocol, error) {
	draft, err := openapi.Draft(ctx, o.Data, o.Location, o.Transport)
	return draft, openAPI, err
}

func (g GraphQL) draft(context.Context) (core.Draft, protocol, error) {
	security, needs, err := securityOf(g.Credential)
	if err != nil {
		return core.Draft{}, graphQL, err
	}
	draft, err := graphql.Draft(graphql.Source{
		Endpoint: g.Endpoint, Schema: g.Schema, Operations: g.Operations, Security: security, Needs: needs,
		Subscriptions: g.Subscriptions != nil,
	})
	return draft, graphQL, err
}

// Compiled is what one source compiles to.
type Compiled struct {
	// Document is the model a host stores and serves.
	Document Document
	// Omitted are the operations Document leaves out, each with its reason: first those the protocol cannot compile,
	// then those the rules every protocol shares leave out, each in source order.
	Omitted []Omission
}

// Omission is an operation a Document leaves out, and why. Its String is "<operation>: <reason>", where the operation
// is "GET /widgets" for OpenAPI and "query Viewer" for GraphQL.
type Omission = core.Omission

// Compile turns source into a Document and the operations it left out. Every protocol ends in the same rules: an
// operation is left out when its name is not an MCP tool name or is taken, when its schemas do not compile, or when an
// input it needs takes the name of an input from elsewhere in the source; operations and inputs are sorted by name; and
// only the definitions kept tools reach are stored. Event types follow the same rules among themselves. It fails when
// neither an operation nor an event type is left.
func Compile(ctx context.Context, source Source) (Compiled, error) {
	if source == nil {
		return Compiled{}, errors.New("no source to compile")
	}
	draft, p, err := source.draft(ctx)
	if err != nil {
		return Compiled{}, err
	}
	catalog, omitted, err := core.Finish(draft)
	if err != nil {
		return Compiled{}, err
	}
	return Compiled{Document: Document{
		Title: draft.Title, Version: draft.Version, Description: draft.Description, Server: catalog.Server, Inputs: catalog.Inputs,
		format: format{p.key, p.version}, definitions: catalog.Definitions, operations: catalog.Operations, events: catalog.Events,
	}, Omitted: omitted}, nil
}

// Introspect fetches the schema of the GraphQL API at endpoint, as the introspection result [GraphQL].Schema takes. It
// sends credential, whose input lookup supplies, through transport, within 30 seconds in all, and reads up to 32 MiB,
// the limits [discover.Get] reads an OpenAPI description within: a schema is a document, and the published schemas of
// large APIs exceed the 1 MiB a tool's result may hold. A host calls it while compiling, never while serving: a
// Document's tools never depend on a live schema.
//
// [discover.Get]: https://pkg.go.dev/github.com/holon-sh/om/discover#Get
func Introspect(ctx context.Context, endpoint string, credential Credential, lookup func(ctx context.Context, name string) (string, bool), transport http.RoundTripper) ([]byte, error) {
	server, err := graphql.Endpoint(endpoint)
	if err != nil {
		return nil, err
	}
	security, _, err := securityOf(credential)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, core.DocumentTimeout)
	defer cancel()
	return graphql.Introspect(ctx, core.NewUpstream(server.String(), nil, lookup, transport), security)
}
