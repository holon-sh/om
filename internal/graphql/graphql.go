// Package graphql is om's GraphQL protocol: trusted documents, the named operations of executable GraphQL documents
// validated against the API's schema, served as one tool per named query or mutation and one event type per named
// subscription. Each operation sends its fixed document as a [GraphQL over HTTP] request and turns the [response] into
// a structured result of the response's data and errors.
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
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Format is the version of the GraphQL model this package writes and serves. A model stores it under the key
// "graphql". Raising it strands stored GraphQL models only.
const Format = 2

// Operation is one named operation of a trusted document: the tool it is listed as and the document om sends for it.
//
// Name is the operation's name, which GraphQL's Name grammar keeps within MCP's tool name characters; it is sent as
// operationName. InputSchema describes the operation's variables, so the validated arguments are sent verbatim as
// variables. OutputSchema describes the structured result: the response's data, exactly as the selection set shapes
// it, and its errors.
type Operation struct {
	core.Tool
	// Document is the operation and every fragment it spreads, printed by om without descriptions, which the
	// specification lets a client remove and which an API on an older edition would reject. It is the only text om
	// ever sends as a query for this tool: an agent chooses arguments, never the document. It also states the
	// operation's Kind, so the model stores no second copy that could contradict it.
	//
	// The model stores no persisted document id. An id this text's hash would give can be computed from it at any
	// time, and an id an API accepts is one that API assigned to the text its own tooling registered.
	Document string        `json:"document"`
	Security core.Security `json:"security,omitempty"`
}

// Kind is an operation's type.
type Kind string

const (
	Query    Kind = "query"
	Mutation Kind = "mutation"
)

// Kind is the operation type the document begins with, as the grammar begins every operation om stores: om prints
// it without the description that could come first. Any white space may surround it, as GraphQL ignores it.
// https://spec.graphql.org/September2025/#OperationDefinition
func (o Operation) Kind() Kind {
	for word := range strings.FieldsSeq(o.Document) {
		return Kind(word)
	}
	return ""
}

// Decode reads the operations of a model whose format is Format. It refuses an operation it could not send as stored:
// one whose document is not a query or a mutation, including one with no document.
func Decode(data json.RawMessage) ([]core.Operation, error) {
	var operations []Operation
	if err := json.Unmarshal(data, &operations); err != nil {
		return nil, err
	}
	decoded := make([]core.Operation, len(operations))
	for i, o := range operations {
		if kind := o.Kind(); kind != Query && kind != Mutation {
			return nil, fmt.Errorf("GraphQL operation %q is not a query or a mutation", o.Name)
		}
		decoded[i] = o
	}
	return decoded, nil
}

// Annotations mark a query read-only, which the GraphQL specification makes it: "a read-only fetch". A mutation gets
// no hints, so clients treat it as possibly destructive and not idempotent.
// https://spec.graphql.org/September2025/#sec-Language.Operations
func (o Operation) Annotations() *mcp.ToolAnnotations {
	if o.Kind() == Query {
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
func (o Operation) Request(arguments json.RawMessage) (core.Request, error) {
	body, err := json.Marshal(struct {
		Query         string          `json:"query"`
		OperationName string          `json:"operationName"`
		Variables     json.RawMessage `json:"variables"`
	}{o.Document, o.Name, arguments})
	if err != nil {
		return core.Request{}, err
	}
	return core.Request{Method: http.MethodPost, Header: http.Header{"Accept": {accept}, "Content-Type": {"application/json"}}, Body: body, Security: o.Security}, nil
}

// envelope is a GraphQL response as om reads it, and, once read, the structured result the agent receives. Data is
// nil when the response has no data or null data, which execution gives when it fails before any field resolves.
// Extensions are a map, as the specification says, so a server's null in their place reads as none.
// https://spec.graphql.org/September2025/#sec-Response-Format
type envelope struct {
	Data       *json.RawMessage           `json:"data"`
	Errors     []fieldError               `json:"errors,omitempty"`
	Extensions map[string]json.RawMessage `json:"extensions,omitzero"`
}

// fieldError is the part of a GraphQL error the agent can act on. Locations are left out: they point into a document
// the agent never wrote. https://spec.graphql.org/September2025/#sec-Errors.Error-Result-Format
type fieldError struct {
	Message    string                     `json:"message"`
	Path       []any                      `json:"path,omitempty"`
	Extensions map[string]json.RawMessage `json:"extensions,omitzero"`
}

// UnmarshalJSON reads one error. The specification requires a message; for an API whose error has none, the message
// is the error as the API sent it, so the agent still reads what went wrong.
func (e *fieldError) UnmarshalJSON(data []byte) error {
	type fields fieldError
	if err := json.Unmarshal(data, (*fields)(e)); err != nil {
		return err
	}
	if e.Message == "" {
		e.Message = string(data)
	}
	return nil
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
func (o Operation) Result(response core.Response) (core.Outcome, error) {
	answer, err := read(response)
	if err != nil {
		return core.Outcome{}, err
	}
	structured, err := json.Marshal(answer)
	if err != nil {
		return core.Outcome{}, err
	}
	return core.Outcome{Text: string(structured), Structured: structured}, nil
}

// read is response as a GraphQL response that executed, with data that is not null, or the refusal Result gives for
// any other response.
//
// Status codes follow GraphQL over HTTP: with application/graphql-response+json, a response with data is 2xx (294
// when it also has errors), and the data of a non-2xx response is not relied on, since an intermediary may have sent
// it; with legacy application/json, the body decides.
func read(response core.Response) (envelope, error) {
	body, err := response.Text()
	if err != nil && response.Status/100 == 2 {
		return envelope{}, err
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	var answer envelope
	parsed := (mediaType == graphQLResponse || mediaType == "application/json") && json.Unmarshal([]byte(body), &answer) == nil
	switch {
	case parsed && answer.Data != nil && (mediaType != graphQLResponse || response.Status/100 == 2):
		return answer, nil
	case parsed && len(answer.Errors) != 0:
		return envelope{}, core.Refusal(failed(response.Status, answer.Errors))
	default:
		return envelope{}, response.Refusal()
	}
}

// failed is the text of an error result: the status and each GraphQL error with its code and path.
//
//	The GraphQL API answered HTTP 200:
//	- Field "nmae" is not defined by type "Repository". (GRAPHQL_VALIDATION_FAILED)
//	- Could not resolve to a Repository with the name 'octocat/nope'. (NOT_FOUND) at repository
func failed(status int, errors []fieldError) string {
	const few = 5 // up to here the pieces of the text fit a small buffer on the stack and are joined once
	const header = "The GraphQL API answered HTTP "
	var pieces []string
	var long *strings.Builder
	if len(errors) <= few {
		pieces = append(make([]string, 0, 3+9*few), header, strconv.Itoa(status), ":")
	} else {
		long = new(strings.Builder)
		fmt.Fprintf(long, header+"%d:", status)
	}
	write := func(before, s, after string) {
		switch {
		case long == nil:
			pieces = append(pieces, before, s, after)
		case long.Len()+len(before)+len(s)+len(after) > long.Cap():
			long.WriteString(before + s + after) // one write, so that the builder grows at most once
		default:
			long.WriteString(before)
			long.WriteString(s)
			long.WriteString(after)
		}
	}
	for _, e := range errors {
		write("\n- ", e.Message, "")
		var code string
		json.Unmarshal(e.Extensions["code"], &code)
		if code != "" {
			write(" (", code, ")")
		}
		if len(e.Path) != 0 {
			segments := make([]string, len(e.Path))
			for i, segment := range e.Path {
				segments[i] = fmt.Sprint(segment)
			}
			write(" at ", strings.Join(segments, "."), "")
		}
	}
	if long == nil {
		return strings.Join(pieces, "")
	}
	return long.String()
}

// Subscription is a named subscription, served as an event type over [GraphQL over SSE] in its distinct connections
// mode: om sends the request a query of the same document sends, asking for text/event-stream, and the API answers
// with next events, each an execution result as a query's answer is, until complete. The RFC defines no way to
// resume, so a subscription always starts from now. GraphQL leaves how a [response stream] is delivered open, and
// GraphQL over HTTP puts subscriptions [out of scope].
//
// [GraphQL over SSE]: https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md
// [response stream]: https://spec.graphql.org/September2025/#sec-Subscription
// [out of scope]: https://graphql.github.io/graphql-over-http/draft/
type Subscription struct {
	core.EventType
	Document string        `json:"document"`
	Security core.Security `json:"security,omitempty"`
}

func DecodeEvents(data json.RawMessage) ([]core.Subscription, error) {
	var subscriptions []Subscription
	if err := json.Unmarshal(data, &subscriptions); err != nil {
		return nil, err
	}
	decoded := make([]core.Subscription, len(subscriptions))
	for i, s := range subscriptions {
		if s.operation().Kind() != "subscription" {
			return nil, fmt.Errorf("GraphQL event type %q is not a subscription", s.Name)
		}
		decoded[i] = s
	}
	return decoded, nil
}

func (s Subscription) operation() Operation {
	return Operation{Tool: core.Tool{Name: s.Name}, Document: s.Document, Security: s.Security}
}

func (s Subscription) Request(arguments json.RawMessage) (core.Request, error) {
	return s.operation().Request(arguments)
}

func (s Subscription) Replays() bool { return false }

func (s Subscription) Occurrence(item core.Item) (json.RawMessage, error) {
	switch item.Type {
	case "next":
		result, err := s.operation().Result(core.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: item.Data})
		return result.Structured, err
	case "complete":
		return nil, io.EOF
	}
	return nil, nil
}
