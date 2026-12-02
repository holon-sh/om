// Package om serves an API as an MCP server, one tool per operation and one event type per event stream. [Compile]
// turns an OpenAPI document, or a GraphQL schema and trusted documents, into a [Document]: a model a host stores as
// JSON and serves with [Document.Handler].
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
	"github.com/holon-sh/om/internal/openapi"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Document is a compiled API: its identity, its server, the inputs a host supplies, and its tools and event types,
// each with the way its protocol reaches the API. Its JSON encoding is the model a host stores between compiling and
// serving.
//
// A Document is servable when [Compile] made it, or when it decoded from a model of a protocol and format this version
// of om serves. Any other Document, including the zero one, decodes without error and is refused by every method, so a
// host reports one refusal, from [Document.Implementation], wherever it asks.
type Document struct {
	Title       string
	Version     string
	Description string
	// Server is the URL every operation is sent to. Its {name} variables are filled from the Inputs that have a
	// Default. A host may replace it with another URL template of the same API; holon replaces it with the app's URL.
	Server string
	Inputs []Input

	format      format
	definitions map[string]json.RawMessage
	operations  []core.Operation
	events      []core.Subscription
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
	// protocol's versions are its own. A model from an om that predates these keys stores its format under "om"; it
	// names no protocol here and is refused, and that om refuses these models as format 0.
	key     string
	name    string
	version int
	decode  func(json.RawMessage) ([]core.Operation, error)
	// decodeEvents reads a model's event types, which it stores beside its operations when it has any.
	decodeEvents func(json.RawMessage) ([]core.Subscription, error)
}

var (
	openAPI = protocol{key: "openapi", name: "OpenAPI", version: openapi.Format, decode: openapi.Decode, decodeEvents: openapi.DecodeEvents}
	graphQL = protocol{key: "graphql", name: "GraphQL", version: graphql.Format, decode: graphql.Decode, decodeEvents: graphql.DecodeEvents}
)

// protocols are every protocol a model may name. A protocol's Source sets its format on compile; a model decodes only
// through this list, so a protocol missing from it fails every round trip test.
var protocols = []protocol{openAPI, graphQL}

// served is the protocol a servable Document's format names, or the refusal every method returns for any other.
func (d Document) served() (protocol, error) {
	for _, p := range protocols {
		switch {
		case d.format.key != p.key:
			continue
		case d.format.version == p.version:
			return p, nil
		default:
			return protocol{}, fmt.Errorf("%s model format %d is not served by this version of om, which serves %s format %d; compile the document again",
				p.name, d.format.version, p.name, p.version)
		}
	}
	return protocol{}, fmt.Errorf("the model names no protocol this version of om serves (%s); compile the document again", known())
}

func known() string {
	names := make([]string, len(protocols))
	for i, p := range protocols {
		names[i] = fmt.Sprintf("%s format %d", p.name, p.version)
	}
	return strings.Join(names, ", ")
}

func (d Document) catalog() core.Catalog {
	return core.Catalog{Server: d.Server, Inputs: d.Inputs, Definitions: d.definitions, Operations: d.operations, Events: d.events}
}

// stored is a model's JSON beside the key that names its protocol: the shared fields, then the operations and, when
// the API has any, the event types, each in the protocol's own shape.
type stored struct {
	Title       string                     `json:"title"`
	Version     string                     `json:"version"`
	Description string                     `json:"description,omitempty"`
	Server      string                     `json:"server"`
	Inputs      []Input                    `json:"inputs"`
	Definitions map[string]json.RawMessage `json:"definitions,omitempty"`
	Operations  json.RawMessage            `json:"operations"`
	Events      json.RawMessage            `json:"events,omitempty"`
}

// MarshalJSON writes the model: the protocol's key with its format first, then the shared fields, then the operations
// and event types in the protocol's own shape. The same Document always encodes to the same bytes, so a host may store
// it by digest.
func (d Document) MarshalJSON() ([]byte, error) {
	if _, err := d.served(); err != nil {
		return nil, err
	}
	operations, err := json.Marshal(d.operations)
	if err != nil {
		return nil, err
	}
	var events json.RawMessage
	if len(d.events) != 0 {
		if events, err = json.Marshal(d.events); err != nil {
			return nil, err
		}
	}
	fields, err := json.Marshal(stored{d.Title, d.Version, d.Description, d.Server, d.Inputs, d.definitions, operations, events})
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "{%q:%d,%s", d.format.key, d.format.version, fields[1:]), nil
}

// UnmarshalJSON reads a model. A model of a protocol or format this version of om does not serve decodes without its
// operations and event types, whose shape it cannot know, and every method then refuses it. A model of a format it
// serves decodes strictly: an operation or event type it cannot send, such as one with an unknown credential, fails
// the decode.
func (d *Document) UnmarshalJSON(data []byte) error {
	var model stored
	if err := json.Unmarshal(data, &model); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	*d = Document{Title: model.Title, Version: model.Version, Description: model.Description, Server: model.Server, Inputs: model.Inputs}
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
	d.definitions = model.Definitions
	if d.operations, err = p.decode(model.Operations); err != nil || model.Events == nil {
		return err
	}
	d.events, err = p.decodeEvents(model.Events)
	return err
}

// Implementation is the MCP server om serves the document as and the options it serves it with. It refuses a model of
// a protocol or format this version of om does not serve.
//
// A document with event types declares the [Events extension], with empty settings: a stored model's event types
// never change, so it sends no list_changed.
//
// [Events extension]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
func (d Document) Implementation() (*mcp.Implementation, *mcp.ServerOptions, error) {
	if _, err := d.served(); err != nil {
		return nil, nil, err
	}
	capabilities := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	if len(d.events) != 0 {
		capabilities.AddExtension(core.EventsExtension, nil)
	}
	return &mcp.Implementation{Name: d.Title, Title: d.Title, Version: d.Version},
		&mcp.ServerOptions{Capabilities: capabilities, SupportedProtocolVersions: []string{"2026-07-28"}}, nil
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
	return d.catalog().Page(cursor)
}

// Tool is the tool named name, standalone, as tools/list shows it, with its schemas as json.RawMessage. It is nil when
// the document has no such tool.
func (d Document) Tool(name string) (*mcp.Tool, error) {
	if _, err := d.served(); err != nil {
		return nil, err
	}
	return d.catalog().Tool(name)
}

// Handler serves the document's operations as [MCP 2026-07-28] tools over Streamable HTTP, statelessly. lookup supplies
// an input's value by name, and whether it is set, as an HTTP basic password may be empty; transport carries the
// upstream requests. It refuses a model it cannot serve with an error, never a panic.
//
// It serves the document's event types too, through the [Events extension]: events/list lists them, and events/stream
// delivers one by push, as a response that stays open for as long as the client and the API both keep it. Each open
// stream holds one request to the API, sent with the inputs lookup supplied as it opened. The handler keeps nothing
// once a stream closes, and a client that reconnects resumes with the cursor it holds. A host must let that response
// outlive its usual request timeouts. Poll and webhook delivery are refused as unsupported.
//
// [MCP 2026-07-28]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools
// [Events extension]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
func (d Document) Handler(lookup func(ctx context.Context, name string) (string, bool), transport http.RoundTripper) (http.Handler, error) {
	implementation, options, err := d.Implementation()
	if err != nil {
		return nil, err
	}
	return d.catalog().Handler(implementation, options, lookup, transport)
}
