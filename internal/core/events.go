package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// EventsExtension identifies the MCP [Events extension], which a server whose catalog has event types declares.
//
// [Events extension]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
const EventsExtension = "io.modelcontextprotocol/events"

// EventType is the protocol-neutral part of one event type: what [events/list] shows for it. A protocol's stored
// subscription embeds it, so its fields are part of every model's JSON.
//
// Name is unique among a catalog's event types. A tool may share it: tools/call and events/stream name different
// things, so an operation the API offers both as one answer and as a stream keeps one name for both. Both schemas
// follow [Tool]'s rules, and PayloadSchema describes the data of every occurrence, which MCP requires to be an object.
//
// The delivery modes are not stored: om delivers every event type by push, so events/list derives them.
//
// [events/list]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
type EventType struct {
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
}

// Listing is the event type as stored, which every protocol's subscription lists by embedding EventType.
func (e EventType) Listing() EventType { return e }

// Subscription is one event type and the way its protocol reads the API's stream of its events. Like an [Operation]
// it is pure: core opens the stream, bounds it, checks each payload and writes every MCP message, so a protocol
// package never sees a connection, a credential value or an MCP notification.
//
// Every stream om reads is a text/event-stream, which both protocols om serves deliver events in. A protocol whose
// events arrive another way needs another kind of [Item], here and in [Upstream.Subscribe], and nothing else.
type Subscription interface {
	// Listing is the event type events/list shows for the subscription, with schemas as stored.
	Listing() EventType
	// Request is what to send to open the stream, for arguments that already satisfy the event type's input schema,
	// as the client sent them; [Upstream.Subscribe] sets its Accept. cursor is the Cursor of the last occurrence the
	// client received, or empty to start from now; a protocol whose streams cannot resume ignores it. A [Refusal] is
	// shown to the client.
	Request(arguments json.RawMessage, cursor string) (Request, error)
	// Refused is what the client reads when the API answers Request without opening a stream: what an agent reads for
	// the same answer to a tool call.
	Refused(Response) Refusal
	// Occurrence is what one item of the stream delivers. A zero Occurrence delivers nothing. A [Refusal] reports
	// one occurrence the API failed to produce and leaves the subscription active; io.EOF says the API completed
	// the stream, so no reconnection would deliver more.
	Occurrence(Item) (Occurrence, error)
	// Replays reports whether the API resumes its stream after a cursor. When it does, every cursor om sends for
	// the event type is a position, non-null even before the API has given one, so a client can be told that
	// delivery starts later than the cursor it sent. When it does not, every cursor is null, as the extension asks
	// of an event type without replay.
	Replays() bool
}

// Item is one event of an upstream text/event-stream as its [interpretation] dispatches it: a comment, an unknown
// field, or an event without data never becomes an Item.
//
// [interpretation]: https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation
type Item struct {
	// Type is the event's type, empty when the event named none.
	Type string
	// Data is the event's data, its lines joined by "\n".
	Data string
	// ID is the id this event set, empty when it set none.
	ID string
	// LastEventID is the stream's last event ID after this event: what a reconnection sends as Last-Event-ID.
	LastEventID string
}

// Occurrence is one event occurrence before core checks it.
type Occurrence struct {
	// Data is the payload, a JSON object. core delivers the occurrence only when Data satisfies the event type's
	// payload schema, and reports any other as an occurrence that failed.
	Data json.RawMessage
	// ID is the API's own identifier of the event, which a client deduplicates occurrences by. core assigns one,
	// unique to the stream, when it is empty.
	ID string
	// Cursor resumes the stream after this occurrence when the client passes it back, through
	// [Subscription.Request]. Empty leaves the subscription where it was: a position only moves forward, so an
	// occurrence that names none never takes the client's cursor away.
	Cursor string
}

// eventType is a subscription compiled to serve: the schemas that check a subscriber's arguments and each payload.
type eventType struct {
	Subscription
	input, payload *jsonschema.Schema
}

// listEventsParams are the params of events/list.
type listEventsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

// listEventsResult is the result of events/list. The SDK sets resultType only on the results it defines, so this one
// carries its own.
type listEventsResult struct {
	mcp.ResultBase
	ResultType string        `json:"resultType"`
	Events     []listedEvent `json:"events"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

// listedEvent is one event type as events/list shows it: standalone, as [Catalog.standalone] makes a tool, and
// deliverable by push alone.
type listedEvent struct {
	EventType
	Delivery []string `json:"delivery"`
}

// anyPayload is the payload schema events/list shows for one larger than a page. The descriptor requires a schema, and
// the stored one still checks every payload.
var anyPayload = json.RawMessage(`{"type":"object"}`)

// eventPage is the page of event types an events/list cursor names, paged as [Catalog.Page] pages tools.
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
			payload = anyPayload
		}
		e.InputSchema, e.PayloadSchema = input, payload
		return listedEvent{e, []string{"push"}}, len(e.Name) + len(e.Description) + len(input) + len(payload), nil
	})
	if err != nil {
		return nil, err
	}
	return &listEventsResult{ResultType: "complete", Events: events, NextCursor: next}, nil
}

// The methods of the Events extension om answers.
const (
	methodListEvents  = "events/list"
	methodStream      = "events/stream"
	methodPoll        = "events/poll"
	methodSubscribe   = "events/subscribe"
	methodUnsubscribe = "events/unsubscribe"
)

// The [error codes] the Events extension adds to JSON-RPC's.
//
// [error codes]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
const (
	codeNotFound          = -32023
	codeForbidden         = -32024
	codeResourceExhausted = -32025
	codeUnsupported       = -32026
)

// eventsError is an error of the Events extension, whose data says which case of its code it is.
func eventsError(code int64, message string, data any) *jsonrpc.Error {
	encoded, _ := json.Marshal(data)
	return &jsonrpc.Error{Code: code, Message: message, Data: encoded}
}

// subscribeParams are the params every Events method but events/list shares, as far as om reads them outside
// events/stream: the name of the event type.
type subscribeParams struct {
	mcp.ParamsBase
	Name string `json:"name"`
}

// admitted is the result the SDK gives an events/stream request it would serve. It never reaches a client: [streams]
// reads it as leave to answer the request itself.
type admitted struct{ mcp.ResultBase }

// offerEvents registers on server every Events method the SDK can carry, with [mcp.AddReceivingCustomMethod]:
//
//   - events/list answers with [Catalog.eventPage];
//   - events/poll and events/subscribe are refused as Unsupported, with data {"feature": "deliveryMode", "value":
//     "poll"} or "webhook", the extension's answer for a delivery mode an event type does not offer;
//   - events/unsubscribe is refused as NotFound, with data {"kind": "subscription"}: om holds no webhook subscription
//     for any key;
//   - events/stream is admitted, so the SDK checks the request as it checks every other, its params' types included,
//     and [streams] answers it.
//
// A catalog without event types registers none, so the SDK answers every events/* request with -32601, as a server
// that does not offer the extension must.
func (c Catalog) offerEvents(server *mcp.Server) error {
	refuse := func(method string, refusal *jsonrpc.Error) error {
		return mcp.AddReceivingCustomMethod(server, method, func(context.Context, *mcp.ServerSession, *subscribeParams) (*admitted, error) {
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
