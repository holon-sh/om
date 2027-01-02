// Package om serves an API as an MCP server, one tool per operation. [Compile] turns an OpenAPI document, a GraphQL
// schema and trusted documents, or a gRPC API's descriptors, into a [Document]: a model a host stores as JSON and
// serves with [Document.Handler].
//
// This package is the whole public surface for compiling and serving. A host never sees an operation's protocol.
package om

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/graphql"
	"github.com/holon-sh/om/internal/rest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Document is a compiled API: its identity, its server, the inputs a host supplies, and its tools, each with the way
// its protocol reaches the API. Its JSON encoding is the model a host stores between compiling and serving.
//
// A Document is servable when [Compile] made it, or when it decoded from a model of a protocol and format this version
// of om serves. Any other Document, including the zero one, decodes without error and is refused by every method, so a
// host reports one refusal, from [Document.Implementation], wherever it asks.
//
// Copies of a Document share its tools, and what [Document.Tools], [Document.Tool] and tools/list derive from them the
// first time one is asked, so a host decodes a model once and keeps the Document.
type Document struct {
	Title       string
	Version     string
	Description string
	// Server is the URL every operation is sent to. Its {name} variables are filled from the Inputs that have a
	// Default. A host may replace it with another URL template of the same API; holon replaces it with the app's URL.
	Server string
	Inputs []Input

	format  format
	catalog *core.Catalog
}

// Input is a value the host supplies by name: a server variable when it has a default, a credential when it has none.
// A credential with Authorization is an OAuth 2.0 access token, which operations send as an [RFC 6750 §2.1] bearer
// token.
//
// [RFC 6750 §2.1]: https://www.rfc-editor.org/rfc/rfc6750.html#section-2.1
type Input = core.Input

// Authorization is the [RFC 8414 §2] issuer of the authorization server that issues an access token and the scopes the
// operations that send it require.
//
// [RFC 8414 §2]: https://www.rfc-editor.org/rfc/rfc8414.html#section-2
type Authorization = core.Authorization

// format is the protocol and version a model's JSON names: the key that holds the version names the protocol.
type format struct {
	key     string
	version int
}

// protocol is one protocol this version of om compiles and serves.
type protocol struct {
	// key is the JSON key that holds a model's format, and it names the protocol, such as "openapi". Each
	// protocol's versions are its own.
	key             string
	name            string
	version, oldest int
	// decode reads a model's operations, and what they share, which is nil for a protocol whose operations stand
	// alone.
	decode       func(operations json.RawMessage, shared []byte) ([]core.Operation, error)
	decodeEvents func(json.RawMessage) ([]core.Subscription, error)
	servers      func(*core.Catalog) []string
	// written is the format a compiled catalog is written in: the oldest that holds it.
	written func(*core.Catalog) int
}

var (
	openAPI = protocol{key: "openapi", name: "OpenAPI", version: rest.Format, oldest: rest.Oldest, decode: alone(rest.Decode), decodeEvents: rest.DecodeEvents,
		servers: rest.Servers, written: rest.Written}
	graphQL = protocol{key: "graphql", name: "GraphQL", version: graphql.Format, oldest: graphql.Format, decode: alone(graphql.Decode), decodeEvents: graphql.DecodeEvents,
		servers: func(*core.Catalog) []string { return nil }, written: func(*core.Catalog) int { return graphql.Format }}
)

// alone is decode for a protocol whose operations share nothing beyond definitions.
func alone(decode func(json.RawMessage) ([]core.Operation, error)) func(json.RawMessage, []byte) ([]core.Operation, error) {
	return func(operations json.RawMessage, _ []byte) ([]core.Operation, error) { return decode(operations) }
}

// protocols are every protocol a model may name. A protocol's Source sets its format on compile; a model decodes only
// through this list, so a protocol missing from it fails every round trip test.
var protocols = []protocol{openAPI, graphQL}

// served is the protocol a servable Document's format names, or the refusal every method returns for any other.
func (d Document) served() (protocol, error) {
	for _, p := range protocols {
		switch {
		case d.format.key != p.key:
			continue
		case p.oldest <= d.format.version && d.format.version <= p.version:
			return p, nil
		default:
			return protocol{}, fmt.Errorf("%s model format %d is not served by this version of om, which serves %s; compile the document again",
				p.name, d.format.version, p.formats())
		}
	}
	return protocol{}, fmt.Errorf("the model names no protocol this version of om serves (%s); compile the document again", known())
}

func known() string {
	names := make([]string, len(protocols))
	for i, p := range protocols {
		names[i] = p.formats()
	}
	return strings.Join(names, ", ")
}

func (p protocol) formats() string {
	if p.oldest == p.version {
		return fmt.Sprintf("%s format %d", p.name, p.version)
	}
	return fmt.Sprintf("%s formats %d to %d", p.name, p.oldest, p.version)
}

// stored is a model's JSON beside the key that names its protocol: the shared fields, then the operations in the
// protocol's own shape.
type stored fields[json.RawMessage, json.RawMessage]

type fields[O, E any] struct {
	Title       string                     `json:"title"`
	Version     string                     `json:"version"`
	Description string                     `json:"description,omitempty"`
	Server      string                     `json:"server"`
	Inputs      []Input                    `json:"inputs"`
	Definitions map[string]json.RawMessage `json:"definitions,omitempty"`
	// Descriptors are what a gRPC model's operations share: the API's FileDescriptorSet. No other protocol writes it.
	Descriptors []byte `json:"descriptors,omitempty"`
	Operations  O      `json:"operations"`
	Events      E      `json:"events,omitempty"`
}

// MarshalJSON writes the model: the protocol's key with its format first, then the shared fields, then the operations
// in the protocol's own shape. The same Document always encodes to the same bytes, so a host may store it by digest.
func (d Document) MarshalJSON() ([]byte, error) {
	if _, err := d.served(); err != nil {
		return nil, err
	}
	model, err := json.Marshal(fields[[]core.Operation, []core.Subscription]{d.Title, d.Version, d.Description, d.Server, d.Inputs,
		d.catalog.Definitions, d.catalog.Shared, d.catalog.Operations, d.catalog.Events})
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "{%q:%d,%s", d.format.key, d.format.version, model[1:]), nil
}

// UnmarshalJSON reads a model. A model of a protocol or format this version of om does not serve decodes without its
// operations, whose shape it cannot know, and every method then refuses it. A model of a format it serves decodes
// strictly: an operation it cannot send, such as one with an unknown credential, fails the decode.
func (d *Document) UnmarshalJSON(data []byte) error {
	var model stored
	if err := json.Unmarshal(data, &model); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	*d = Document{Title: model.Title, Version: model.Version, Description: model.Description, Server: model.Server, Inputs: model.Inputs,
		catalog: &core.Catalog{}}
	for _, p := range protocols {
		version, named := keys[p.key]
		if !named {
			continue
		}
		if d.format.key != "" {
			return fmt.Errorf("the model names both %q and %q as its protocol", d.format.key, p.key)
		}
		if err := json.Unmarshal(version, &d.format.version); err != nil {
			return fmt.Errorf("model format %q: %w", p.key, err)
		}
		d.format.key = p.key
	}
	p, err := d.served()
	if err != nil {
		return nil
	}
	d.catalog.Definitions, d.catalog.Shared = model.Definitions, model.Descriptors
	if d.catalog.Operations, err = p.decode(model.Operations, model.Descriptors); err != nil || model.Events == nil {
		return err
	}
	d.catalog.Events, err = p.decodeEvents(model.Events)
	return err
}

// Implementation is the MCP server om serves the document as and the options it serves it with. It refuses a model of
// a protocol or format this version of om does not serve.
func (d Document) Implementation() (*mcp.Implementation, *mcp.ServerOptions, error) {
	if _, err := d.served(); err != nil {
		return nil, nil, err
	}
	capabilities := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	if len(d.catalog.Events) != 0 {
		capabilities.AddExtension(core.EventsExtension, nil)
	}
	return &mcp.Implementation{Name: d.Title, Title: d.Title, Version: d.Version},
		&mcp.ServerOptions{Capabilities: capabilities, SupportedProtocolVersions: []string{"2026-07-28"}}, nil
}

// Servers is every server the document's operations are sent to: Server, then those an OpenAPI [Path Item Object] or
// [Operation Object] names in its place.
//
// [Path Item Object]: https://spec.openapis.org/oas/v3.1.0.html#path-item-object
// [Operation Object]: https://spec.openapis.org/oas/v3.1.0.html#operation-object
func (d Document) Servers() ([]string, error) {
	p, err := d.served()
	if err != nil {
		return nil, err
	}
	return append([]string{d.Server}, p.servers(d.catalog)...), nil
}

// Tools is the page of tools a tools/list cursor names: as many standalone tools as fit in 256 KiB of names,
// descriptions and schemas, and at least one. Its cacheScope is public, since a model's tools do not depend on who
// asks, and its ttlMs is a minute. A cursor Tools did not issue is [invalid params].
//
// A tool whose output schema is larger than 256 KiB, with the definitions it references, is listed without it: clients
// cannot take a megabyte per tool. Its results are still structured and checked against that schema.
//
// [invalid params]: https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/pagination#error-handling
func (d Document) Tools(cursor string) (*mcp.ListToolsResult, error) {
	if _, err := d.served(); err != nil {
		return nil, err
	}
	return d.catalog.Page(cursor)
}

// Tool is the tool named name, standalone, as tools/list shows it, with its schemas as json.RawMessage. It is nil when
// the document has no such tool.
func (d Document) Tool(name string) (*mcp.Tool, error) {
	if _, err := d.served(); err != nil {
		return nil, err
	}
	return d.catalog.Tool(name)
}

// Caller invokes a Document's tools directly, without MCP HTTP framing.
type Caller = core.Caller

// Caller checks the document and returns a [Caller] that invokes operations directly. lookup supplies an input's value
// by name, and whether it is set, as a server variable that is not set takes its default; transport carries the
// upstream requests.
func (d Document) Caller(lookup func(ctx context.Context, name string) (string, bool), transport http.RoundTripper) (*Caller, error) {
	if _, err := d.served(); err != nil {
		return nil, err
	}
	return d.catalog.Caller(core.NewUpstream(d.Server, d.Inputs, lookup, transport))
}

// Handler serves the document's operations as [MCP 2026-07-28] tools over Streamable HTTP, statelessly. lookup supplies
// an input's value by name, and whether it is set, as a server variable that is not set takes its default; transport
// carries the upstream requests. It refuses a model it cannot serve with an error, never a panic.
//
// It serves the document's event types too, by push through the [Events extension]: each events/stream holds its
// response, and one request to the API, open for as long as both sides keep them, so a host must let that response
// outlive its usual request timeouts. An event type that resumes from a cursor, as an OpenAPI event stream does, is
// served by poll as well: each events/poll reads the API's stream for at most ten seconds.
//
// [MCP 2026-07-28]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools
// [Events extension]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
func (d Document) Handler(lookup func(ctx context.Context, name string) (string, bool), transport http.RoundTripper) (http.Handler, error) {
	implementation, options, err := d.Implementation()
	if err != nil {
		return nil, err
	}
	return d.catalog.Handler(implementation, options, core.NewUpstream(d.Server, d.Inputs, lookup, transport))
}
