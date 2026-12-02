package openapi

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
)

// Subscription is one OpenAPI operation whose answer is an event stream: the event type it is listed as and the GET
// that opens the stream.
//
// It stores no method. Only a GET is an event type: a client reopens a subscription whenever a connection drops, and
// an event type carries no annotations that could warn a host the way a tool's do, so opening one must be [safe].
// Server-sent events define reconnection for a GET alone.
//
// [safe]: https://www.rfc-editor.org/rfc/rfc9110.html#section-9.2.1
type Subscription struct {
	core.EventType
	Path       string        `json:"path"`
	Parameters []Parameter   `json:"parameters,omitempty"`
	Security   core.Security `json:"security,omitempty"`
}

// DecodeEvents reads the event types of a model whose format is Format, as strictly as [Decode] reads its operations:
// a subscription this package cannot send fails the whole model, and so does one with a form parameter, since a GET
// sends no body.
func DecodeEvents(data json.RawMessage) ([]core.Subscription, error) {
	var subscriptions []Subscription
	if err := json.Unmarshal(data, &subscriptions); err != nil {
		return nil, err
	}
	decoded := make([]core.Subscription, len(subscriptions))
	for i, s := range subscriptions {
		if err := sendable(s.Name, s.Path, s.Parameters); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(s.Parameters, func(p Parameter) bool { return p.In == Form }) {
			return nil, fmt.Errorf("event type %s: a GET sends no form body", s.Name)
		}
		decoded[i] = s
	}
	return decoded, nil
}

// Request is the GET the operation's tool would send for the same arguments, whose answer is the stream core asks for.
// A cursor is the last event ID the client received, sent as [Last-Event-ID], which is how an event stream resumes. No
// event ID holds a NUL, CR or LF, so a cursor with one is not one om issued.
//
// [Last-Event-ID]: https://html.spec.whatwg.org/multipage/server-sent-events.html#the-last-event-id-header
func (s Subscription) Request(arguments json.RawMessage, cursor string) (core.Request, error) {
	request, err := Operation{Method: http.MethodGet, Path: s.Path, Parameters: s.Parameters, Security: s.Security}.Request(arguments)
	if err != nil {
		return core.Request{}, err
	}
	switch {
	case strings.ContainsAny(cursor, "\x00\r\n"):
		return core.Request{}, core.Refusal("The cursor is not one om issued.")
	case cursor != "":
		request.Header.Set("Last-Event-ID", cursor)
	}
	return request, nil
}

// Refused is the status and body, as [Operation.Result] refuses an answer.
func (s Subscription) Refused(response core.Response) core.Refusal { return response.Refusal() }

// Replays is true: a server-sent event stream resumes after a [Last-Event-ID], and a document does not say whether
// its API honors one.
//
// [Last-Event-ID]: https://html.spec.whatwg.org/multipage/server-sent-events.html#the-last-event-id-header
func (s Subscription) Replays() bool { return true }

// Occurrence delivers every item, as the object OpenAPI 3.2 makes of a [server-sent event] before a schema sees it:
// {"data": ..., "event": ..., "id": ...}, each a string, with event and id present when the event set them. That
// object is what the operation's itemSchema describes, so the payload schema is the itemSchema, unchanged, and JSON
// inside data stays the string the document says it is, described by its contentSchema.
//
// The occurrence's ID is the event's id, and its cursor the stream's last event ID. A stream that never sends an id
// has neither: core names its occurrences, and it cannot resume.
//
// [server-sent event]: https://spec.openapis.org/oas/v3.2.0.html#special-considerations-for-server-sent-events
func (s Subscription) Occurrence(item core.Item) (core.Occurrence, error) {
	data, err := json.Marshal(struct {
		Data  string `json:"data"`
		Event string `json:"event,omitempty"`
		ID    string `json:"id,omitempty"`
	}{item.Data, item.Type, item.ID})
	return core.Occurrence{Data: data, ID: item.ID, Cursor: item.LastEventID}, err
}

// genericEvent is the schema OpenAPI 3.2 gives for any [server-sent event], the payload schema of a stream whose Media
// Type Object has no itemSchema: every document before 3.2, where the media type still says what the response is.
// om's items never hold retry, which sets the reconnection time of a stream om does not reconnect.
//
// [server-sent event]: https://spec.openapis.org/oas/v3.2.0.html#special-considerations-for-server-sent-events
var genericEvent = map[string]any{
	"type":     "object",
	"required": []any{"data"},
	"properties": map[string]any{
		"data":  map[string]any{"type": "string"},
		"event": map[string]any{"type": "string"},
		"id":    map[string]any{"type": "string"},
		"retry": map[string]any{"type": "integer", "minimum": 0},
	},
}

// eventStream is the event type of op, nil when op is none, and whether op is a tool as well. A GET with a 2xx response
// whose content includes text/event-stream is an event type, sent, named and described as its tool would be, except
// that a Last-Event-ID header parameter is no argument: the cursor sends it. Its payload schema is that Media Type
// Object's itemSchema, converted as any schema is, or genericEvent without one; two 2xx responses that both stream
// must agree on it. It is a tool as well only when a 2xx response has other content a tool call can return, which
// [resultSchema] types without the stream.
//
// Any other method is unchanged: its stream is the answer to one action, which a tool call still reads to its end
// within core's limits.
func eventStream(builder schemaBuilder, item *openapi3.PathItem, op *openapi3.Operation, method, path string) (event *Subscription, isTool bool, err error) {
	if method != http.MethodGet {
		return nil, true, nil
	}
	var payload any
	responses := op.Responses.Map()
	for _, status := range slices.Sorted(maps.Keys(responses)) {
		content := responses[status].Value.Content
		if !strings.HasPrefix(status, "2") {
			continue
		}
		isTool = isTool || len(content) != 0 && !onlyStream(content)
		media := content[core.EventStream]
		if media == nil {
			continue
		}
		var item any = genericEvent
		if media.ItemSchema != nil {
			if item, err = builder.convert(media.ItemSchema); err != nil {
				return nil, false, fmt.Errorf("response %s: %w", status, err)
			}
		}
		if payload != nil && !reflect.DeepEqual(payload, item) {
			return nil, false, fmt.Errorf("response %s describes another event stream than an earlier 2xx response", status)
		}
		payload = item
	}
	if payload == nil {
		return nil, true, nil
	}
	sent, _, err := compileOperation(builder, item, op, method, path, "last-event-id")
	if err != nil {
		return nil, false, err
	}
	payloadSchema, err := json.Marshal(payload)
	return &Subscription{
		EventType: core.EventType{Name: sent.Name, Description: cmp.Or(sent.Description, sent.Title), InputSchema: sent.InputSchema, PayloadSchema: payloadSchema},
		Path:      path, Parameters: sent.Parameters, Security: sent.Security,
	}, isTool, err
}

// onlyStream reports whether a response's content is an event stream alone. A GET answers it as its event type, never
// as a tool's result.
func onlyStream(content openapi3.Content) bool {
	return len(content) == 1 && content[core.EventStream] != nil
}
