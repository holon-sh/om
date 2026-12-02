package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// EventsExtension identifies the [MCP Events extension], which om serves event types through, by push.
//
// [MCP Events extension]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
const EventsExtension = "io.modelcontextprotocol/events"

type EventType struct {
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
}

func (e EventType) Listing() EventType { return e }

// Subscription is one event type and the way its protocol reads the API's [event stream] of it. Like an [Operation]
// it is pure: Request opens the stream from a cursor, and Occurrence makes one item an occurrence, a zero one for
// none, a [Refusal] for one that failed, or io.EOF when the API completed the stream. An event type that Replays has
// a cursor from its first notification, and one that does not has a null cursor throughout.
//
// [event stream]: https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation
type Subscription interface {
	Listing() EventType
	Request(arguments json.RawMessage, cursor string) (Request, error)
	Occurrence(Item) (Occurrence, error)
	Replays() bool
}

type Item struct {
	Type, Data, ID, LastEventID string
}

type Occurrence struct {
	Data       json.RawMessage
	ID, Cursor string
}

type eventType struct {
	Subscription
	input, payload *jsonschema.Schema
}

type listEventsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type listEventsResult struct {
	mcp.ResultBase
	ResultType string        `json:"resultType"`
	Events     []listedEvent `json:"events"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type listedEvent struct {
	EventType
	Delivery []string `json:"delivery"`
}

func (c Catalog) eventPage(cursor string) (*listEventsResult, error) {
	events, next, err := paged(c.Events, cursor, func(s Subscription) (listedEvent, int, error) {
		e := s.Listing()
		input, err := c.expand(e.InputSchema, false)
		if err != nil {
			return listedEvent{}, 0, err
		}
		payload, err := c.expand(e.PayloadSchema, true)
		if err != nil {
			return listedEvent{}, 0, err
		}
		if payload == nil {
			payload = json.RawMessage(`{"type":"object"}`)
		}
		e.InputSchema, e.PayloadSchema = input, payload
		return listedEvent{e, []string{"push"}}, len(e.Name) + len(e.Description) + len(input) + len(payload), nil
	})
	if err != nil {
		return nil, err
	}
	return &listEventsResult{ResultType: "complete", Events: events, NextCursor: next}, nil
}

const (
	methodListEvents  = "events/list"
	methodStream      = "events/stream"
	methodPoll        = "events/poll"
	methodSubscribe   = "events/subscribe"
	methodUnsubscribe = "events/unsubscribe"
)

// The [error codes] of the Events extension.
//
// [error codes]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
const (
	codeNotFound          = -32023
	codeForbidden         = -32024
	codeResourceExhausted = -32025
	codeUnsupported       = -32026
)

func eventsError(code int64, message string, data any) *jsonrpc.Error {
	encoded, _ := json.Marshal(data)
	return &jsonrpc.Error{Code: code, Message: message, Data: encoded}
}

type admitted struct{ mcp.ResultBase }

func (c Catalog) offerEvents(server *mcp.Server) error {
	refuse := func(method string, refusal *jsonrpc.Error) error {
		return mcp.AddReceivingCustomMethod(server, method, func(context.Context, *mcp.ServerSession, *streamParams) (*admitted, error) {
			return nil, refusal
		})
	}
	unsupported := func(mode string) *jsonrpc.Error {
		return eventsError(codeUnsupported, "Unsupported delivery mode", map[string]string{"feature": "deliveryMode", "value": mode})
	}
	return errors.Join(
		mcp.AddReceivingCustomMethod(server, methodListEvents, func(_ context.Context, _ *mcp.ServerSession, params *listEventsParams) (*listEventsResult, error) {
			if params == nil {
				return c.eventPage("")
			}
			return c.eventPage(params.Cursor)
		}),
		mcp.AddReceivingCustomMethod(server, methodStream, func(context.Context, *mcp.ServerSession, *streamParams) (*admitted, error) {
			return &admitted{}, nil
		}),
		refuse(methodPoll, unsupported("poll")),
		refuse(methodSubscribe, unsupported("webhook")),
		refuse(methodUnsubscribe, eventsError(codeNotFound, "Subscription not found", map[string]string{"kind": "subscription"})),
	)
}
