package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	mcphttp "github.com/holon-sh/mcp-bridge/http"
	"github.com/holon-sh/mcp-bridge/proxy"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// streams answers events/stream, [push delivery] of the Events extension, and hands every other request to the SDK.
// It is the one MCP response om writes itself. The SDK answers a request with one JSON body, cannot send a
// notification it does not define, and keeps a stream alive with a comment where the extension requires a data frame
// that carries the cursor; when the SDK serves push delivery, the answer moves into the method [Catalog.offerEvents]
// already registers, and this type goes.
//
// One events/stream request is one upstream request. The subscription is the pair, and it ends when either ends: om
// holds no subscription between requests, so every replica serves any subscription and the client's cursor is the only
// state that outlives a connection.
//
// [push delivery]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
type streams struct {
	events   map[string]eventType
	upstream Upstream
	// sdk admits each events/stream request before streams answers it, and answers every other request.
	sdk http.Handler
}

// named are the methods of the Events extension whose request names an event type.
var named = []string{methodPoll, methodStream, methodSubscribe, methodUnsubscribe}

// ServeHTTP answers one request.
//
// For events/poll, events/stream, events/subscribe and events/unsubscribe, a missing Mcp-Name header, or one that is
// not params.name, is HTTP 400 with HeaderMismatch, as the extension's [routing headers] require; the SDK checks the
// header only for the methods it defines. The other three then go to sdk, which refuses them.
//
// For events/stream, named by the Mcp-Method header as the SDK's own routing reads it:
//
//  1. Admit. The request, body intact, is served to sdk into a recorder. The SDK checks it as it checks any request:
//     the Host of a loopback listener, the protocol version, Mcp-Method against the body, the request's _meta and the
//     types of its params. Unless the SDK answers with the [admitted] result, its answer is the client's, byte for
//     byte.
//  2. Subscribe. [streams.subscribe] checks what the extension adds. A failure is a JSON-RPC error and no stream.
//  3. Open and deliver. [subscription.serve] opens the upstream stream and writes the client's.
//
// [routing headers]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
func (s streams) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.Header.Get(proxy.HeaderMethod)
	if !slices.Contains(named, method) {
		s.sdk.ServeHTTP(w, r)
		return
	}
	message := mcphttp.ReadMessage(w, r, mcp.DefaultMaxRequestBodyBytes)
	if message == nil {
		return
	}
	request, _ := message.(*jsonrpc.Request)
	if request == nil {
		s.sdk.ServeHTTP(w, r)
		return
	}
	var params streamParams
	_ = json.Unmarshal(request.Params, &params)
	if names := r.Header.Values(proxy.HeaderName); len(names) != 1 || names[0] != params.Name {
		mcphttp.WriteError(w, http.StatusBadRequest, request.ID, proxy.Mismatch(proxy.HeaderName))
		return
	}
	if method != methodStream {
		s.sdk.ServeHTTP(w, r)
		return
	}
	admission := httptest.NewRecorder()
	s.sdk.ServeHTTP(admission, r)
	if answer, _ := jsonrpc.DecodeMessage(admission.Body.Bytes()); admission.Code != http.StatusOK || !isResult(answer) {
		maps.Copy(w.Header(), admission.Header())
		w.WriteHeader(admission.Code)
		_, _ = w.Write(admission.Body.Bytes())
		return
	}
	subscription, refusal := s.subscribe(request.ID, params)
	if refusal != nil {
		respond(w, request.ID, refusal)
		return
	}
	subscription.serve(r.Context(), w, s.upstream)
}

// isResult reports whether the SDK answered with a result, which for events/stream is the [admitted] one.
func isResult(answer jsonrpc.Message) bool {
	response, ok := answer.(*jsonrpc.Response)
	return ok && response.Error == nil
}

// respond answers a request with refusal, at the HTTP status the transport gives its code.
func respond(w http.ResponseWriter, id jsonrpc.ID, refusal *jsonrpc.Error) {
	mcphttp.WriteError(w, cmp.Or(proxy.ErrorStatus(refusal.Code), http.StatusOK), id, refusal)
}

// streamParams are the params of events/stream. An absent cursor is a null one.
type streamParams struct {
	mcp.ParamsBase
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	Cursor      *string         `json:"cursor"`
	MaxAgeMs    *int64          `json:"maxAgeMs"`
	HeartbeatMs *int64          `json:"heartbeatMs"`
}

// subscription is one admitted events/stream request: everything om knows of a subscription, for as long as the
// request is open. Only the goroutine that serves the request reads or writes it.
type subscription struct {
	// id is the request's ID, which every message of the stream carries as its subscriptionId.
	id    jsonrpc.ID
	event eventType
	// request opens the upstream stream.
	request Request
	// at is where the client stands in the API's stream: where [resume] starts it, then the cursor of the last
	// occurrence read. The cursor a client holds is at's text.
	at position
	// truncated says the stream starts later than the cursor the client sent.
	truncated bool
	// heartbeat is the granted interval.
	heartbeat time.Duration
	// stream names the occurrences whose API gave them no ID, and delivered counts them.
	stream    string
	delivered int
}

// subscribe is the subscription an admitted request asks for, or the error that refuses it:
//
//   - NotFound, with data {"kind": "event"}, for a name that is no event type;
//   - InvalidParams for arguments that do not satisfy the input schema, or that [Subscription.Request] refuses, and
//     for a cursor om did not issue.
//
// Where the stream starts is [resume]'s answer for the cursor and maxAgeMs the client sent.
func (s streams) subscribe(id jsonrpc.ID, params streamParams) (*subscription, *jsonrpc.Error) {
	event, found := s.events[params.Name]
	if !found {
		return nil, eventsError(codeNotFound, "Event type not found", map[string]string{"kind": "event"})
	}
	raw, err := arguments(event.input, params.Arguments)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("Input validation error: Invalid arguments for event type %s: %v", params.Name, err)}
	}
	at, truncated, refusal := resume(event.Replays(), params.Cursor, params.MaxAgeMs, time.Now())
	if refusal != nil {
		return nil, refusal
	}
	request, err := event.Request(raw, at.cursor)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: string(refusalOf(err))}
	}
	return &subscription{id: id, event: event, request: request, at: at, truncated: truncated, heartbeat: grant(params.HeartbeatMs), stream: rand.Text()}, nil
}

// position is a cursor om issues: the cursor of the protocol's last [Occurrence], which [Subscription.Request] resumes
// from, and when om had read the API's stream up to it. An event stream carries no time, so the time om read it is how
// om honors maxAgeMs. Its text is "<Unix milliseconds>:<protocol cursor>", opaque to clients as the extension makes
// every cursor. The zero position is a null cursor, which only an event type that does not replay has. For one that
// replays, a position without a protocol cursor ("<Unix milliseconds>:") is now, before the API has named one.
type position struct {
	read   time.Time
	cursor string
}

// MarshalJSON writes the cursor a client holds for p: null for the zero position.
func (p position) MarshalJSON() ([]byte, error) {
	if p.read.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(strconv.FormatInt(p.read.UnixMilli(), 10) + ":" + p.cursor)
}

// resume is where a subscription starts for the cursor and maxAgeMs a client sent, at now, and whether that is later
// than the cursor. It is a pure function of them, so a client resumes the same way on any replica.
//
//   - An event type that does not replay starts from now with a null cursor, whatever the client sent.
//   - A null cursor starts from now, at the position of now, so notifications/events/active carries a cursor.
//   - A cursor that maxAgeMs does not exclude resumes after it. Everything the API sends after it is newer than the
//     cursor, so nothing older than the floor is replayed.
//   - A cursor read before now minus maxAgeMs, or one without a protocol cursor, starts from the position of now,
//     truncated: om cannot seek the API's stream by time, and the extension lets such a server reset to now and say
//     so. The cursor beside truncated is never null, since a client reports a gap only with one.
//
// A cursor om did not issue is InvalidParams. Each heartbeat stamps the position again, so a quiet stream's cursor
// does not age out.
func resume(replays bool, cursor *string, maxAgeMs *int64, now time.Time) (at position, truncated bool, refusal *jsonrpc.Error) {
	switch {
	case !replays:
		return position{}, false, nil
	case cursor == nil:
		return position{read: now}, false, nil
	}
	milliseconds, protocol, found := strings.Cut(*cursor, ":")
	read, err := strconv.ParseInt(milliseconds, 10, 64)
	switch {
	case !found || err != nil:
		return position{}, false, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("invalid cursor %q", *cursor)}
	case protocol == "", maxAgeMs != nil && now.UnixMilli()-read > *maxAgeMs:
		return position{read: now}, true, nil
	}
	return position{time.UnixMilli(read), protocol}, false, nil
}

// openGrace is how long om waits for the API's answer before it confirms a subscription whose stream has not opened.
const openGrace = 5 * time.Second

// writeTimeout is how long one frame of a stream may take to write.
const writeTimeout = 10 * time.Second

// The bounds of the heartbeat interval om grants. Thirty seconds is the extension's default. A client may ask for a
// shorter one, down to five seconds; a longer one would outlast idle timeouts om cannot see.
const (
	defaultHeartbeat = 30 * time.Second
	minHeartbeat     = 5 * time.Second
)

// grant is the heartbeat interval om grants a client that suggested one, or none.
func grant(suggested *int64) time.Duration {
	if suggested == nil {
		return defaultHeartbeat
	}
	return time.Duration(min(max(*suggested, minHeartbeat.Milliseconds()), defaultHeartbeat.Milliseconds())) * time.Millisecond
}

// serve opens the upstream stream and delivers it until either side ends it, after which the upstream connection is
// closed.
//
// [Upstream.Subscribe] sends the upstream request, and om waits up to [openGrace] for the API's answer before it writes
// any byte of its own. An API that does not open a stream in that time is a JSON-RPC error and no stream: Forbidden
// for 403 ([RFC 9110 §15.5.4]), which ends the subscription for a client, and otherwise an internal error whose
// data.reason is the refusal an agent reads for a tool, which a client retries: a 401 is the host's credential, and
// the next request reads it afresh. An API may hold its response headers until its first event, so after the grace om
// confirms the subscription and keeps waiting; a refusal that arrives later ends the stream the same way, as
// notifications/events/terminated or notifications/events/error.
//
// [RFC 9110 §15.5.4]: https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.4
func (s *subscription) serve(ctx context.Context, w http.ResponseWriter, upstream Upstream) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	opened, reads := make(chan error, 1), make(chan read)
	go func() {
		stream, err := upstream.Subscribe(ctx, s.request)
		opened <- err
		if err != nil {
			return
		}
		defer close(reads)
		for item, err := range stream {
			select {
			case reads <- read{item, err}:
			case <-ctx.Done():
				return
			}
		}
	}()
	grace := time.NewTimer(openGrace)
	defer grace.Stop()
	select {
	case err := <-opened:
		if err != nil {
			respond(w, s.id, s.unopened(err))
			return
		}
	case <-grace.C:
	case <-ctx.Done():
		return
	}
	s.deliver(ctx, w, opened, reads)
}

// read is one pair of the upstream stream: an item, or the error that ended the stream other than cleanly, which is
// the last pair before the stream closes.
type read struct {
	item Item
	err  error
}

// unopened is the Events error for an API that did not open its stream: Forbidden for 403, which ends a subscription,
// and otherwise an upstream error a client retries. Its reason is the event type's [Subscription.Refused].
func (s *subscription) unopened(err error) *jsonrpc.Error {
	var answer Unopened
	switch {
	case !errors.As(err, &answer):
		return upstreamError(refusalOf(err))
	case answer.Status == http.StatusForbidden:
		return eventsError(codeForbidden, "Forbidden", map[string]string{"reason": string(s.event.Refused(answer.Response))})
	}
	return upstreamError(s.event.Refused(answer.Response))
}

func upstreamError(reason Refusal) *jsonrpc.Error {
	return eventsError(jsonrpc.CodeInternalError, "Upstream error", map[string]string{"reason": string(reason)})
}

// deliver writes the stream: notifications/events/active first, then what each read of the upstream stream becomes,
// and a heartbeat whenever the granted interval passes with nothing written. It is the stream's only writer. opened
// carries the API's answer when it came after the grace.
//
// The stream ends in one of four ways. Only the last ends the subscription: the extension's client opens
// events/stream again, after a jittered delay and with its last cursor, whenever a stream ends any other way, and om
// never reconnects upstream itself.
//
//   - The client aborts the request. deliver returns, which stops the range and closes the upstream connection.
//   - The API ends its stream cleanly, or completes it ([Subscription.Occurrence] returns io.EOF). deliver writes the
//     empty result as the final frame. A client that opens the stream again resumes after its cursor, or from now
//     when the event type's streams cannot resume.
//   - The upstream stream breaks. deliver returns without a final frame, so the client sees the connection drop.
//   - An event exceeds what one event may hold. The same event would end every stream that resumes before it, so
//     deliver writes notifications/events/terminated with ResourceExhausted, then the empty result.
//
// A frame that is not written within [writeTimeout] ends the stream as a drop, so a client that stopped reading does
// not hold an upstream connection open.
func (s *subscription) deliver(ctx context.Context, w http.ResponseWriter, opened <-chan error, reads <-chan read) {
	w.Header().Set("Content-Type", EventStream)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	heartbeat := time.NewTimer(s.heartbeat)
	defer heartbeat.Stop()
	send := func(n notification) bool {
		heartbeat.Reset(s.heartbeat)
		return s.notify(w, n) == nil
	}
	if !send(notification{"active", map[string]any{"cursor": s.at, "truncated": s.truncated, "heartbeatMs": s.heartbeat.Milliseconds()}}) {
		return
	}
	for {
		select {
		case err := <-opened:
			if err == nil {
				opened = nil
				continue
			}
			refusal, method := s.unopened(err), "error"
			if refusal.Code == codeForbidden {
				method = "terminated"
			}
			if send(notification{method, map[string]any{"error": refusal}}) {
				_ = s.end(w)
			}
			return
		case next, open := <-reads:
			switch {
			case !open:
				_ = s.end(w)
				return
			case errors.Is(next.err, Oversized):
				exhausted := eventsError(codeResourceExhausted, string(Oversized), map[string]any{"limit": "eventSize", "max": eventLimit})
				if send(notification{"terminated", map[string]any{"error": exhausted}}) {
					_ = s.end(w)
				}
				return
			case next.err != nil:
				return
			}
			n, completed := s.occurred(next.item)
			switch {
			case completed:
				_ = s.end(w)
				return
			case n != nil && !send(*n):
				return
			}
		case <-heartbeat.C:
			s.advance(time.Now(), "")
			if !send(notification{"heartbeat", map[string]any{"cursor": s.at}}) {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// notification is one notifications/events/* message of a stream, before notify adds the subscriptionId.
type notification struct {
	// method is the notification's name after "notifications/events/": active, event, heartbeat, error or
	// terminated.
	method string
	params map[string]any
}

// notify sends n as one frame of the stream, with the subscription's ID in its _meta.
func (s *subscription) notify(w http.ResponseWriter, n notification) error {
	n.params["_meta"] = s.meta()
	params, err := json.Marshal(n.params)
	if err != nil {
		return err
	}
	return frame(w, &jsonrpc.Request{Method: "notifications/events/" + n.method, Params: params})
}

// end sends the empty result, with the subscription's ID in its _meta, as the frame that ends the stream.
func (s *subscription) end(w http.ResponseWriter) error {
	result, err := json.Marshal(map[string]any{"resultType": "complete", "_meta": s.meta()})
	if err != nil {
		return err
	}
	return frame(w, &jsonrpc.Response{ID: s.id, Result: result})
}

func (s *subscription) meta() map[string]any {
	return map[string]any{mcp.MetaKeySubscriptionID: s.id.Raw()}
}

// frame writes message as one SSE data frame. A frame that is not written within writeTimeout fails.
func frame(w http.ResponseWriter, message jsonrpc.Message) error {
	data, err := jsonrpc.EncodeMessage(message)
	if err != nil {
		return err
	}
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	return controller.Flush()
}

// occurred is what one upstream item becomes, and whether the API completed the stream with it. It is pure apart from
// advancing s: the cursor moves to the occurrence's, an occurrence without an ID is named after the stream and its
// count, and its timestamp is when om read it, since an event stream carries no time of its own.
//
//   - A zero Occurrence becomes nothing.
//   - An occurrence whose data satisfies the payload schema becomes notifications/events/event.
//   - A [Refusal], or data that does not satisfy the payload schema, becomes notifications/events/error with the
//     refusal as data.reason, and the subscription stays active.
func (s *subscription) occurred(item Item) (message *notification, completed bool) {
	occurrence, err := s.event.Occurrence(item)
	switch {
	case errors.Is(err, io.EOF):
		return nil, true
	case err != nil:
		return failed(refusalOf(err)), false
	case occurrence.Data == nil:
		return nil, false
	}
	at := time.Now()
	s.advance(at, occurrence.Cursor)
	if err := conforms(s.event.payload, occurrence.Data); err != nil {
		return failed(Refusal(fmt.Sprintf("The upstream event does not match the event type's payload schema: %v", err))), false
	}
	id := occurrence.ID
	if id == "" {
		s.delivered++
		id = s.stream + "-" + strconv.Itoa(s.delivered)
	}
	return &notification{"event", map[string]any{
		"eventId": id, "name": s.event.Listing().Name, "timestamp": at.UTC(), "data": occurrence.Data, "cursor": s.at,
	}}, false
}

func failed(reason Refusal) *notification {
	return &notification{"error", map[string]any{"error": upstreamError(reason)}}
}

// advance moves the subscription to at, and to cursor when the API named one. A null cursor stays null.
func (s *subscription) advance(at time.Time, cursor string) {
	if s.at.read.IsZero() {
		return
	}
	s.at.read = at
	if cursor != "" {
		s.at.cursor = cursor
	}
}
