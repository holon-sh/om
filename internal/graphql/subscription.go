package graphql

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/holon-sh/om/internal/core"
)

// Subscription is one named subscription of a trusted document, delivered over [GraphQL over SSE]: the event type it
// is listed as and the document om sends for it. Its fields are an [Operation]'s, with the payload schema where a tool
// has an output schema: every event of the [response stream] is an execution result, so a payload is what a query's
// structured result is.
//
// The GraphQL specification leaves how a response stream is delivered open, and GraphQL over HTTP puts subscriptions
// [out of scope]. GraphQL over SSE is the transport om reads because it needs nothing a query does not have, as
// [Subscription.Request] shows.
//
// [GraphQL over SSE]: https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md
// [response stream]: https://spec.graphql.org/September2025/#sec-Subscription
// [out of scope]: https://graphql.github.io/graphql-over-http/draft/
type Subscription struct {
	core.EventType
	// Document is the subscription and every fragment it spreads, as [Operation.Document] is.
	Document string        `json:"document"`
	Security core.Security `json:"security,omitempty"`
}

// subscription is the Kind of a Subscription's document.
const subscription Kind = "subscription"

// DecodeEvents reads the event types of a model whose format is Format. It refuses one it could not send as stored:
// one whose document is not a subscription, including one with no document.
func DecodeEvents(data json.RawMessage) ([]core.Subscription, error) {
	var subscriptions []Subscription
	if err := json.Unmarshal(data, &subscriptions); err != nil {
		return nil, err
	}
	decoded := make([]core.Subscription, len(subscriptions))
	for i, s := range subscriptions {
		if s.operation().Kind() != subscription {
			return nil, fmt.Errorf("GraphQL event type %q is not a subscription", s.Name)
		}
		decoded[i] = s
	}
	return decoded, nil
}

// operation is the operation whose request opens the subscription's stream: the same document, sent the same way.
func (s Subscription) operation() Operation {
	return Operation{Tool: core.Tool{Name: s.Name}, Document: s.Document, Security: s.Security}
}

// Request is the POST a query of the same document sends: in [distinct connections] mode an operation request is a
// GraphQL over HTTP request, whose answer is the event stream core asks for. The cursor is ignored, as Replays says.
//
// [distinct connections]: https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md#distinct-connections-mode
func (s Subscription) Request(arguments json.RawMessage, _ string) (core.Request, error) {
	return s.operation().Request(arguments)
}

// Refused is what a query reads for the same answer: the GraphQL errors the API sent, or else its status and body,
// which is also what an answer with data is: an API that executes the subscription as one request does not stream it.
func (s Subscription) Refused(response core.Response) core.Refusal {
	var refusal core.Refusal
	if _, err := read(response); errors.As(err, &refusal) {
		return refusal
	}
	return response.Refusal()
}

// Replays is false: the RFC defines no way to resume a response stream and gives an event no id, so a subscription
// always starts from now.
func (s Subscription) Replays() bool { return false }

// Occurrence reads one event of the stream. The RFC defines two: next carries one execution result as its data, and
// complete says the response stream has ended.
//
//   - next with data that is not null delivers the execution result as [Operation.Result] structures a query's:
//     {"data", "errors", "extensions"}, partial or not.
//   - next with errors and no data is a [core.Refusal] listing them, as a query's is. The RFC sends a request error
//     this way too, on an accepted connection, followed by complete.
//   - next with anything else is a refusal that quotes it.
//   - complete is io.EOF.
//   - Any other event delivers nothing.
//
// No occurrence has an ID or a cursor: the RFC gives an event neither.
func (s Subscription) Occurrence(item core.Item) (core.Occurrence, error) {
	switch item.Type {
	case "complete":
		return core.Occurrence{}, io.EOF
	case "next":
	default:
		return core.Occurrence{}, nil
	}
	var result envelope
	switch err := json.Unmarshal([]byte(item.Data), &result); {
	case err == nil && result.Data != nil:
		data, err := json.Marshal(result)
		return core.Occurrence{Data: data}, err
	case err == nil && len(result.Errors) != 0:
		return core.Occurrence{}, core.Refusal(failed("The GraphQL API sent errors and no data:", result.Errors))
	}
	return core.Occurrence{}, core.Refusal("The GraphQL API sent a next event that is not an execution result: " + item.Data)
}
