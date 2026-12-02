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

// Subscription is an operation whose answer is an event stream. It is always a GET: a client reopens a subscription
// whenever its connection drops, so opening one must be [safe]. It resumes after a cursor by sending it as
// [Last-Event-ID], and delivers each event as the object OpenAPI 3.2 makes of a [server-sent event], which the
// itemSchema describes, or genericEvent without one.
//
// [safe]: https://www.rfc-editor.org/rfc/rfc9110.html#section-9.2.1
// [Last-Event-ID]: https://html.spec.whatwg.org/multipage/server-sent-events.html#the-last-event-id-header
// [server-sent event]: https://spec.openapis.org/oas/v3.2.0.html#special-considerations-for-server-sent-events
type Subscription struct {
	core.EventType
	Path       string        `json:"path"`
	Parameters []Parameter   `json:"parameters,omitempty"`
	Security   core.Security `json:"security,omitempty"`
}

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
		decoded[i] = s
	}
	return decoded, nil
}

func (s Subscription) Request(arguments json.RawMessage, cursor string) (core.Request, error) {
	request, err := Operation{Method: http.MethodGet, Path: s.Path, Parameters: s.Parameters, Security: s.Security}.Request(arguments)
	if err != nil {
		return core.Request{}, err
	}
	request.Header.Set("Accept", core.EventStream)
	if cursor != "" {
		request.Header.Set("Last-Event-ID", cursor)
	}
	return request, nil
}

func (s Subscription) Replays() bool { return true }

func (s Subscription) Occurrence(item core.Item) (core.Occurrence, error) {
	data, err := json.Marshal(struct {
		Data  string `json:"data"`
		Event string `json:"event,omitempty"`
		ID    string `json:"id,omitempty"`
	}{item.Data, item.Type, item.ID})
	return core.Occurrence{Data: data, ID: item.ID, Cursor: item.LastEventID}, err
}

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
		var itemSchema any = genericEvent
		if media.ItemSchema != nil {
			if itemSchema, err = builder.convert(media.ItemSchema); err != nil {
				return nil, false, fmt.Errorf("response %s: %w", status, err)
			}
		}
		if payload != nil && !reflect.DeepEqual(payload, itemSchema) {
			return nil, false, fmt.Errorf("response %s describes another event stream than an earlier 2xx response", status)
		}
		payload = itemSchema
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

func onlyStream(content openapi3.Content) bool {
	return len(content) == 1 && content[core.EventStream] != nil
}
