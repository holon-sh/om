package graphql

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/holon-sh/om/internal/core"
)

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

func (s Subscription) Request(arguments json.RawMessage, _ string) (core.Request, error) {
	request, err := s.operation().Request(arguments)
	if err != nil {
		return core.Request{}, err
	}
	request.Header.Set("Accept", core.EventStream)
	return request, nil
}

func (s Subscription) Replays() bool { return false }

func (s Subscription) Occurrence(item core.Item) (core.Occurrence, error) {
	switch item.Type {
	case "next":
		result, err := s.operation().Result(core.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: item.Data})
		return core.Occurrence{Data: result.Structured}, err
	case "complete":
		return core.Occurrence{}, io.EOF
	}
	return core.Occurrence{}, nil
}
