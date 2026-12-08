package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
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

// Bridge wraps served with optional search/describe/call discovery and legacy 2025 Streamable HTTP client support.
func Bridge(served http.Handler, search bool, tool func(string) (*mcp.Tool, error)) http.Handler {
	if search {
		served = mcphttp.WithSearch(served, proxy.MaxMessageBytes)
	}
	return mcphttp.WithLegacyClients(served, proxy.MaxMessageBytes, func(_ *http.Request, call proxy.Request) (json.RawMessage, error) {
		found, err := tool(call.Name)
		if err != nil || found == nil {
			return nil, err
		}
		return found.InputSchema.(json.RawMessage), nil
	})
}

// streams answers events/stream, the extension's [push delivery], and hands every other request to the SDK, which
// cannot stream a method it does not define. The SDK still admits each events/stream first, and streams checks the
// [routing headers] the SDK checks only for its own methods. Each events/stream holds one upstream request, so om
// keeps nothing between requests: a client resumes from its cursor, and a stream ends with the empty result only when
// the API ends it, or with terminated when the API refuses the principal ([RFC 9110 §15.5.4]) or an event is too large
// to deliver.
//
// [push delivery]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
// [routing headers]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
// [RFC 9110 §15.5.4]: https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.4
type streams struct {
	events   map[string]eventType
	upstream Upstream
	sdk      http.Handler
}

func (s streams) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.Header.Get(proxy.HeaderMethod)
	if !slices.Contains([]string{methodPoll, methodStream, methodSubscribe, methodUnsubscribe}, method) {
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
	answer, _ := jsonrpc.DecodeMessage(admission.Body.Bytes())
	if response, ok := answer.(*jsonrpc.Response); admission.Code != http.StatusOK || !ok || response.Error != nil {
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

func respond(w http.ResponseWriter, id jsonrpc.ID, refusal *jsonrpc.Error) {
	mcphttp.WriteError(w, cmp.Or(proxy.ErrorStatus(refusal.Code), http.StatusOK), id, refusal)
}

// streamParams are the params of events/stream and events/poll, which share all but heartbeatMs and maxEvents.
type streamParams struct {
	mcp.ParamsBase
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	Cursor      *string         `json:"cursor"`
	MaxAgeMs    *int64          `json:"maxAgeMs"`
	HeartbeatMs *int64          `json:"heartbeatMs"`
	MaxEvents   *int64          `json:"maxEvents"`
}

type subscription struct {
	id        jsonrpc.ID
	event     eventType
	request   Request
	at        position
	truncated bool
	heartbeat time.Duration
}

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
	request, err := event.Request(raw)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: string(refusalOf(err))}
	}
	return &subscription{id: id, event: event, request: request, at: at, truncated: truncated, heartbeat: grant(params.HeartbeatMs)}, nil
}

type position struct {
	read   time.Time
	cursor string
}

func (p position) MarshalJSON() ([]byte, error) {
	if p.read.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(strconv.FormatInt(p.read.UnixMilli(), 10) + ":" + p.cursor)
}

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

const (
	openGrace        = 5 * time.Second
	writeTimeout     = 10 * time.Second
	defaultHeartbeat = 30 * time.Second
	minHeartbeat     = 5 * time.Second
)

func grant(suggested *int64) time.Duration {
	if suggested == nil {
		return defaultHeartbeat
	}
	return time.Duration(min(max(*suggested, minHeartbeat.Milliseconds()), defaultHeartbeat.Milliseconds())) * time.Millisecond
}

func (s *subscription) serve(ctx context.Context, w http.ResponseWriter, upstream Upstream) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	opened, pulls, reads := make(chan error, 1), make(chan struct{}, 1), make(chan read, 1)
	defer close(pulls)
	go func() {
		stream, err := upstream.Subscribe(ctx, s.request, s.at.cursor)
		opened <- err
		if err != nil {
			return
		}
		pull, stop := iter.Pull2(stream)
		defer stop()
		defer close(reads)
		for range pulls {
			next, err, more := pull()
			if !more {
				return
			}
			reads <- read{next, err}
		}
	}()
	grace := time.NewTimer(openGrace)
	defer grace.Stop()
	select {
	case err := <-opened:
		if err != nil {
			respond(w, s.id, unopened(err))
			return
		}
	case <-grace.C:
	case <-ctx.Done():
		return
	}
	s.deliver(ctx, w, opened, pulls, reads)
}

type read struct {
	dispatched
	err error
}

func unopened(err error) *jsonrpc.Error {
	var answer Unopened
	switch {
	case !errors.As(err, &answer):
		return upstreamError(refusalOf(err))
	case answer.Status == http.StatusForbidden:
		return eventsError(codeForbidden, "Forbidden", map[string]string{"reason": string(answer.Refusal())})
	}
	return upstreamError(answer.Refusal())
}

func upstreamError(reason Refusal) *jsonrpc.Error {
	return eventsError(jsonrpc.CodeInternalError, "Upstream error", map[string]string{"reason": string(reason)})
}

func (s *subscription) deliver(ctx context.Context, w http.ResponseWriter, opened <-chan error, pulls chan<- struct{}, reads <-chan read) {
	w.Header().Set("Content-Type", EventStream)
	heartbeat := time.NewTimer(s.heartbeat)
	defer heartbeat.Stop()
	send := func(n notification) bool {
		heartbeat.Reset(s.heartbeat)
		return s.notify(w, n) == nil
	}
	if !send(notification{"active", map[string]any{"cursor": s.at, "truncated": s.truncated, "heartbeatMs": s.heartbeat.Milliseconds()}}) {
		return
	}
	pulls <- struct{}{}
	for {
		select {
		case err := <-opened:
			if err == nil {
				opened = nil
				continue
			}
			refusal, method := unopened(err), "error"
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
				exhausted := eventsError(codeResourceExhausted, string(Oversized), map[string]string{"limit": "eventSize"})
				if send(notification{"terminated", map[string]any{"error": exhausted}}) {
					_ = s.end(w)
				}
				return
			case next.err != nil:
				return
			}
			n, completed := s.occurred(next.dispatched)
			switch {
			case completed:
				_ = s.end(w)
				return
			case n != nil && !send(*n):
				return
			}
			pulls <- struct{}{}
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

type notification struct {
	method string
	params map[string]any
}

func (s *subscription) notify(w http.ResponseWriter, n notification) error {
	n.params["_meta"] = s.meta()
	params, err := json.Marshal(n.params)
	if err != nil {
		return err
	}
	return frame(w, &jsonrpc.Request{Method: "notifications/events/" + n.method, Params: params})
}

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

func (s *subscription) occurred(next dispatched) (message *notification, completed bool) {
	occurrence, err := s.occurrence(next)
	switch {
	case errors.Is(err, io.EOF):
		return nil, true
	case err != nil:
		return failed(refusalOf(err)), false
	case occurrence == nil:
		return nil, false
	}
	occurrence["cursor"] = s.at
	return &notification{"event", occurrence}, false
}

// occurrence is the EventOccurrence next delivers, without the cursor that push alone carries on each one, and moves
// the subscription past it. It is nil for an item that delivers none, with a [Refusal] for one that fails, and with
// io.EOF when the API completed the stream.
func (s *subscription) occurrence(next dispatched) (map[string]any, error) {
	data, err := s.event.Occurrence(next.Item)
	if err != nil || data == nil {
		return nil, err
	}
	at := time.Now()
	s.advance(at, next.lastEventID)
	if err := conforms(s.event.payload, data); err != nil {
		return nil, Refusal(fmt.Sprintf("The upstream event does not match the event type's payload schema: %v", err))
	}
	return map[string]any{"eventId": cmp.Or(next.ID, rand.Text()), "name": s.event.Listing().Name, "timestamp": at.UTC(), "data": data}, nil
}

func failed(reason Refusal) *notification {
	return &notification{"error", map[string]any{"error": upstreamError(reason)}}
}

func (s *subscription) advance(at time.Time, cursor string) {
	if s.at.read.IsZero() {
		return
	}
	s.at.read = at
	if cursor != "" {
		s.at.cursor = cursor
	}
}
