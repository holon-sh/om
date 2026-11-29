// Package graphql is om's GraphQL protocol: trusted documents, the named operations of executable GraphQL documents
// validated against the API's schema, served as one tool per named query or mutation. Each operation sends its fixed
// document as a [GraphQL over HTTP] request and turns the [response] into a structured result of the response's data
// and errors.
//
// Only this package knows GraphQL, and only compiling parses it: a stored operation carries its document as text and
// its schemas as JSON Schema, so serving needs no GraphQL parser.
//
// [GraphQL over HTTP]: https://graphql.github.io/graphql-over-http/draft/
// [response]: https://spec.graphql.org/September2025/#sec-Response
package graphql

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Format is the version of the GraphQL model this package writes and serves. A model stores it under the key
// "graphql". Raising it strands stored GraphQL models only.
const Format = 1

// Operation is one named operation of a trusted document: the tool it is listed as and the document om sends for it.
//
// Name is the operation's name, which GraphQL's Name grammar keeps within MCP's tool name characters; it is sent as
// operationName. InputSchema describes the operation's variables, so the validated arguments are sent verbatim as
// variables. OutputSchema describes the structured result: the response's data, exactly as the selection set shapes
// it, and its errors.
type Operation struct {
	core.Tool
	Kind Kind `json:"kind"`
	// Document is the operation and every fragment it spreads, printed by om without descriptions, which the
	// specification lets a client remove and which an API on an older edition would reject. It is the only text om
	// ever sends as a query for this tool: an agent chooses arguments, never the document.
	//
	// The model stores no persisted document id. An id this text's hash would give can be computed from it at any
	// time, and an id an API accepts is one that API assigned to the text its own tooling registered.
	Document string        `json:"document"`
	Security core.Security `json:"security,omitempty"`
}

// Kind is an operation's type. A subscription never compiles: it answers with a stream, not one response.
type Kind string

const (
	Query    Kind = "query"
	Mutation Kind = "mutation"
)

// Decode reads the operations of a model whose format is Format. It refuses an operation it could not send as stored:
// one without a document, or of a kind other than query or mutation.
func Decode(data json.RawMessage) ([]core.Operation, error) {
	var operations []Operation
	if err := json.Unmarshal(data, &operations); err != nil {
		return nil, err
	}
	decoded := make([]core.Operation, len(operations))
	for i, o := range operations {
		switch {
		case o.Kind != Query && o.Kind != Mutation:
			return nil, fmt.Errorf("GraphQL operation %q has unknown kind %q", o.Name, o.Kind)
		case o.Document == "":
			return nil, fmt.Errorf("GraphQL operation %q has no document", o.Name)
		}
		decoded[i] = o
	}
	return decoded, nil
}

func (o Operation) Listing() core.Tool { return o.Tool }

// Annotations mark a query read-only, which the GraphQL specification makes it: "a read-only fetch". A mutation gets
// no hints, so clients treat it as possibly destructive and not idempotent.
// https://spec.graphql.org/September2025/#sec-Language.Operations
func (o Operation) Annotations() *mcp.ToolAnnotations {
	if o.Kind == Query {
		return &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	return nil
}

// graphQLResponse is the media type a GraphQL over HTTP server answers in when it follows the current draft.
const graphQLResponse = "application/graphql-response+json"

// accept asks for graphQLResponse, whose status codes say whether the request executed, and accepts the legacy
// application/json that most servers still send. https://graphql.github.io/graphql-over-http/draft/#sec-Accept
const accept = graphQLResponse + ", application/json;q=0.9"

// Request is a POST of the operation's document with the arguments as its variables. It never sends onError: the
// output schema is right only under the specification's default error propagation.
// https://graphql.github.io/graphql-over-http/draft/#sec-POST
func (o Operation) Request(arguments core.Arguments) (core.Request, error) {
	body, err := json.Marshal(struct {
		Query         string          `json:"query"`
		OperationName string          `json:"operationName"`
		Variables     json.RawMessage `json:"variables"`
	}{o.Document, o.Name, arguments.Raw})
	if err != nil {
		return core.Request{}, err
	}
	return core.Request{Method: http.MethodPost, Header: http.Header{"Accept": {accept}}, Body: body, Security: o.Security}, nil
}

// envelope is a GraphQL response as om reads it. Data is nil when the response has no data entry, and "null" when
// execution failed before any field resolved.
type envelope struct {
	Data       json.RawMessage `json:"data"`
	Errors     []fieldError    `json:"errors"`
	Extensions json.RawMessage `json:"extensions"`
}

// fieldError is the part of a GraphQL error the agent can act on. Locations are left out: they point into a document
// the agent never wrote.
type fieldError struct {
	Message    string            `json:"message"`
	Path       []json.RawMessage `json:"path,omitempty"`
	Extensions json.RawMessage   `json:"extensions,omitempty"`
}

// UnmarshalJSON reads one error. The specification requires a message; for an API whose error has none, the message
// is the error as the API sent it, so the agent still reads what went wrong.
// https://spec.graphql.org/September2025/#sec-Errors.Error-Result-Format
func (e *fieldError) UnmarshalJSON(data []byte) error {
	type fields fieldError
	if err := json.Unmarshal(data, (*fields)(e)); err != nil {
		return err
	}
	if e.Message == "" {
		e.Message = string(data)
	}
	e.Extensions = object(e.Extensions)
	return nil
}

// object is raw when it is a JSON object, and nothing otherwise. The specification makes extensions a map, so a
// server that sends null or another value in its place has sent none, and its results still match the output schema.
// https://spec.graphql.org/September2025/#sec-Response-Format
func object(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	return raw
}

// Result turns the response into what the agent receives.
//
//   - A response with data that is not null succeeds, partial or not. The structured result is {"data", "errors",
//     "extensions"}: data is checked by core against the selection set's schema, which still holds for partial data
//     because GraphQL nulls the nearest nullable parent of a field that failed. errors, when present, say which paths
//     are missing and why. extensions, when present, carry what the API reports beside the data, such as the query
//     cost Shopify and Saleor send, which an agent can use to pace its calls.
//   - Any other response with GraphQL errors is an error result listing them: a request error, or an execution that
//     failed at a non-null root field.
//   - Anything else is an error result naming the HTTP status and body, as an OpenAPI operation's failure does:
//     "HTTP 502: Bad gateway".
//
// Partial data is a success, never an error result. An error result reaches a typed client as a thrown error and
// reaches some hosts' models without its structured content, and it invites a retry, which repeats the side effects
// of a mutation that partly succeeded.
//
// Status codes follow GraphQL over HTTP: with application/graphql-response+json, a response with data is 2xx (294
// when it also has errors), and the data of a non-2xx response is not relied on, since an intermediary may have sent
// it; with legacy application/json, the body decides.
func (o Operation) Result(response core.Response) (core.Outcome, error) {
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	var answer envelope
	parsed := (mediaType == graphQLResponse || mediaType == "application/json") && json.Unmarshal([]byte(response.Body), &answer) == nil
	executed := parsed && answer.Data != nil && string(answer.Data) != "null" && (mediaType != graphQLResponse || response.Status/100 == 2)
	if !executed {
		switch {
		case parsed && len(answer.Errors) != 0:
			return core.Outcome{}, core.Refusal(failed(response.Status, answer.Errors))
		case response.Body == "":
			return core.Outcome{}, core.Refusal(fmt.Sprintf("HTTP %d", response.Status))
		default:
			return core.Outcome{}, core.Refusal(fmt.Sprintf("HTTP %d: %s", response.Status, response.Body))
		}
	}
	structured, err := json.Marshal(struct {
		Data       json.RawMessage `json:"data"`
		Errors     []fieldError    `json:"errors,omitempty"`
		Extensions json.RawMessage `json:"extensions,omitempty"`
	}{answer.Data, answer.Errors, object(answer.Extensions)})
	if err != nil {
		return core.Outcome{}, err
	}
	return core.Outcome{Text: string(structured), Structured: structured}, nil
}

// failed is the text of an error result: the status and each GraphQL error with its code and path.
//
//	The GraphQL API answered HTTP 200:
//	- Field "nmae" is not defined by type "Repository". (GRAPHQL_VALIDATION_FAILED)
//	- Could not resolve to a Repository with the name 'octocat/nope'. (NOT_FOUND) at repository
func failed(status int, errors []fieldError) string {
	text := fmt.Sprintf("The GraphQL API answered HTTP %d:", status)
	for _, e := range errors {
		text += "\n- " + e.Message
		var extensions struct{ Code string }
		if json.Unmarshal(e.Extensions, &extensions) == nil && extensions.Code != "" {
			text += " (" + extensions.Code + ")"
		}
		if len(e.Path) != 0 {
			segments := make([]string, len(e.Path))
			for i, segment := range e.Path {
				segments[i] = strings.Trim(string(segment), `"`)
			}
			text += " at " + strings.Join(segments, ".")
		}
	}
	return text
}
