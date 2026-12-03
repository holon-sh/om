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
	"github.com/holon-sh/om/internal/rest"
)

var genericEvent = map[string]any{
	"type":     "object",
	"required": []any{"data"},
	"properties": map[string]any{
		"data":  map[string]any{"type": "string"},
		"event": map[string]any{"type": "string"},
		"id":    map[string]any{"type": "string"},
	},
}

func eventStream(builder schemaBuilder, item *openapi3.PathItem, op *openapi3.Operation, method, path string) (event *rest.Subscription, isTool bool, err error) {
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
	return &rest.Subscription{
		EventType: core.EventType{Name: sent.Name, Description: cmp.Or(sent.Description, sent.Title), InputSchema: sent.InputSchema, PayloadSchema: payloadSchema},
		Server:    sent.Server, Path: path, Parameters: sent.Parameters, Security: sent.Security,
	}, isTool, err
}

func onlyStream(content openapi3.Content) bool {
	return len(content) == 1 && content[core.EventStream] != nil
}
