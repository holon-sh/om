// Package core is what every protocol om serves shares: the MCP tool catalog, the JSON Schema definitions tools share,
// the inputs a host supplies, credentials, the limits on each upstream exchange, and the MCP server itself.
//
// core knows no protocol. A protocol package, such as internal/openapi, compiles its source into a [Draft] of
// [Operation]s, and each Operation says, as pure functions, what to send for a call ([Operation.Request]) and what the
// agent receives for the answer ([Operation.Result]). core does all I/O: it fills the server URL, attaches credentials,
// sends, bounds the exchange, and checks results against output schemas. A protocol package never sees a credential
// value, an http.Client or a lookup function.
//
// Operation's methods take core types, so only packages inside om can implement it.
package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool is the protocol-neutral part of one operation: the MCP tool it is listed as. A protocol's stored operation embeds
// it, so its fields are part of every model's JSON.
//
// InputSchema is a JSON Schema 2020-12 object schema whose root "type" is the string "object". Both schemas reference
// shared definitions only as "#/$defs/<Name>", which resolve in the catalog's Definitions, and store no "$schema".
type Tool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
}

// Listing is the tool as stored, which every protocol's operation lists by embedding Tool.
func (t Tool) Listing() Tool { return t }

// Operation is one tool and the way its protocol reaches the API.
type Operation interface {
	// Listing is the tool tools/list shows for the operation, with schemas as stored.
	Listing() Tool
	// Annotations are the hints the protocol gives about the operation's effect, such as HTTP's safe and idempotent
	// methods.
	Annotations() *mcp.ToolAnnotations
	// Request is what to send for arguments that already satisfy the tool's input schema, the object as the client
	// sent it, so numbers keep their precision. A [Refusal] is shown to the agent.
	Request(arguments json.RawMessage) (Request, error)
	// Result is what the agent receives for the API's answer. A [Refusal] is shown to the agent. When the tool has an
	// output schema, core checks Outcome.Structured against it before any agent sees it.
	Result(Response) (Outcome, error)
}

func Decode[T, V any](data json.RawMessage, as func(T) (V, error)) ([]V, error) {
	var items []T
	err := json.Unmarshal(data, &items)
	if err != nil {
		return nil, err
	}
	decoded := make([]V, len(items))
	for i, item := range items {
		if decoded[i], err = as(item); err != nil {
			return nil, err
		}
	}
	return decoded, nil
}

// Request is what an operation sends, before core fills in the server and the credentials.
type Request struct {
	Server string
	Method string
	// Path is appended to the server URL. It is empty or begins with "/", and it is already percent-encoded.
	Path string
	// Header never carries a credential: core attaches Security after the operation builds the request.
	Header http.Header
	// Query and Cookies are percent-encoded name and value pairs, in the order they are sent.
	Query   []Pair
	Cookies []Pair
	// Body is sent when it is not nil, as the Content-Type in Header.
	Body []byte
	// Security is every credential the request carries, attached by core from the host's inputs.
	Security Security
}

// Pair is one name and value, already encoded for where it is sent.
type Pair struct{ Name, Value string }

// Response is the API's answer, read within the limits of the [Upstream] that exchanged it.
type Response struct {
	Status int
	Header http.Header
	Body   string
	URL    *url.URL
	// Trailer is the fields the API sent after the body, where gRPC puts a call's status.
	Trailer http.Header
	// ProtoMajor is the major version of HTTP the exchange ran over: 2 for HTTP/2, which gRPC needs.
	ProtoMajor int
}

// Text is the body as text, which is UTF-8, as JSON is: https://www.rfc-editor.org/rfc/rfc8259.html#section-8.1
func (r Response) Text() (string, error) {
	switch {
	case utf8.ValidString(r.Body):
		return r.Body, nil
	case r.Header.Get("Content-Type") != "":
		return "", Refusal(fmt.Sprintf("The upstream response (%s) is not UTF-8.", r.Header.Get("Content-Type")))
	}
	return "", Refusal("The upstream response is not UTF-8.")
}

// Refusal is what the agent sees for a response its protocol does not read as an answer: "HTTP 502: Bad gateway",
// or "HTTP 503" when the body is empty or not text.
func (r Response) Refusal() Refusal {
	if text, err := r.Text(); err == nil && text != "" {
		return Refusal(fmt.Sprintf("HTTP %d: %s", r.Status, text))
	}
	return Refusal(fmt.Sprintf("HTTP %d", r.Status))
}

// Outcome is a call's result before core checks it.
type Outcome struct {
	// Text is the result's content, empty for none: text when it is UTF-8, and otherwise the bytes of a response of its
	// Content-Type.
	Text string
	// Structured is the result's structuredContent. It is set exactly when the tool has an output schema, and core
	// refuses the result unless it satisfies that schema.
	Structured json.RawMessage
}

// Refusal is an error whose text the agent sees. Any other error a call meets reaches the agent only as "Could not
// complete the upstream request."
type Refusal string

func (r Refusal) Error() string { return string(r) }
