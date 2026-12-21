package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"

	"github.com/holon-sh/om"
	"github.com/holon-sh/om/discover"
	"github.com/holon-sh/om/internal/core"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// Engine hosts compiled Documents and suspended sans-I/O HTTP tasks behind a
// framed [uint32 LE metaLen][JSON meta][raw body] protocol shared by the WASM
// reactor and Go tests.
type Engine struct {
	mu      sync.Mutex
	nextDoc uint64
	docs    map[uint64]*docEntry
	nextTsk uint64
	tasks   map[uint64]*task
}

func NewEngine() *Engine {
	return &Engine{docs: map[uint64]*docEntry{}, tasks: map[uint64]*task{}}
}

func encodeFrame(meta, data []byte) []byte {
	out := make([]byte, 4+len(meta)+len(data))
	binary.LittleEndian.PutUint32(out[:4], uint32(len(meta)))
	copy(out[4:], meta)
	copy(out[4+len(meta):], data)
	return out
}

func decodeFrame(raw []byte) (meta, data []byte, err error) {
	if len(raw) < 4 {
		return nil, nil, errors.New("truncated frame")
	}
	n := int(binary.LittleEndian.Uint32(raw[:4]))
	if n > len(raw)-4 {
		return nil, nil, errors.New("frame header exceeds payload")
	}
	return raw[4 : 4+n], raw[4+n:], nil
}

type docEntry struct {
	doc om.Document

	mu       sync.Mutex
	caller   *om.Caller
	base     http.Handler
	handlers [2]http.Handler // [0]: direct, [1]: search
}

func (d *docEntry) getCaller() (*om.Caller, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.caller == nil {
		caller, err := d.doc.Caller(contextLookup, contextTransport{})
		if err != nil {
			return nil, err
		}
		d.caller = caller
	}
	return d.caller, nil
}

func (d *docEntry) getHandler(search bool) (http.Handler, error) {
	slot := 0
	if search {
		slot = 1
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if h := d.handlers[slot]; h != nil {
		return h, nil
	}
	if d.base == nil {
		h, err := d.doc.Handler(contextLookup, contextTransport{})
		if err != nil {
			return nil, err
		}
		d.base = h
	}
	d.handlers[slot] = core.Bridge(d.base, search, d.doc.Tool)
	return d.handlers[slot], nil
}

func mcpMethod(hdr http.Header, body []byte) string {
	if method := hdr.Get("Mcp-Method"); method != "" {
		return method
	}
	var msg struct{ Method string }
	_ = json.Unmarshal(body, &msg)
	return msg.Method
}

type (
	inputsKey        struct{}
	taskKey          struct{}
	contextTransport struct{}
)

func contextLookup(ctx context.Context, name string) (string, bool) {
	inputs, _ := ctx.Value(inputsKey{}).(map[string]string)
	v, ok := inputs[name]
	return v, ok
}

func (contextTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t, _ := req.Context().Value(taskKey{}).(*task)
	if t == nil {
		return nil, errors.New("no HTTP task attached to context")
	}
	return t.roundTrip(req)
}

type credentialSpec struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

func (c *credentialSpec) toOM() (om.Credential, error) {
	if c == nil {
		return nil, nil
	}
	switch c.Kind {
	case "bearer":
		return om.BearerToken{}, nil
	case "apiKeyHeader":
		return om.APIKeyHeader{Name: c.Name}, nil
	default:
		return nil, fmt.Errorf("unknown credential kind %q", c.Kind)
	}
}

type callRequest struct {
	Op         string              `json:"op"`
	Document   uint64              `json:"document"`
	Location   string              `json:"location"`
	Fetch      bool                `json:"fetch"`
	Endpoint   string              `json:"endpoint"`
	Operations map[string]string   `json:"operations"`
	Credential *credentialSpec     `json:"credential"`
	Server     string              `json:"server"`
	Cursor     string              `json:"cursor"`
	Name       string              `json:"name"`
	Arguments  json.RawMessage     `json:"arguments"`
	Inputs     map[string]string   `json:"inputs"`
	Method     string              `json:"method"`
	Path       string              `json:"path"`
	Headers    map[string][]string `json:"headers"`
	Stream     bool                `json:"stream"`
	Search     bool                `json:"search"`
	Target     string              `json:"target"`
}

type httpRequestMsg struct {
	Method   string              `json:"method"`
	URL      string              `json:"url"`
	Headers  map[string][]string `json:"headers,omitempty"`
	Stream   bool                `json:"stream,omitempty"`
	Deadline int64               `json:"deadline,omitempty"`
}

type resumeRequest struct {
	Task    uint64              `json:"task"`
	Status  int                 `json:"status,omitempty"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    []byte              `json:"-"`
	More    bool                `json:"more,omitempty"`
	Error   string              `json:"error,omitempty"`
	Timeout bool                `json:"timeout,omitempty"`
	Cancel  bool                `json:"cancel,omitempty"`
}

type stepResponse struct {
	State   string              `json:"state"` // "done", "http", "http_read", "write", "error"
	Task    uint64              `json:"task,omitempty"`
	Request *httpRequestMsg     `json:"request,omitempty"`
	Status  int                 `json:"status,omitempty"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    []byte              `json:"-"`
	Result  any                 `json:"result,omitempty"`
	Error   string              `json:"error,omitempty"`
	Code    int64               `json:"code,omitempty"`
}

type docMeta struct {
	Document    uint64     `json:"document"`
	Title       string     `json:"title"`
	Version     string     `json:"version"`
	Description string     `json:"description,omitempty"`
	Server      string     `json:"server"`
	Inputs      []om.Input `json:"inputs"`
}

type omissionJSON struct {
	Operation string `json:"operation"`
	Reason    string `json:"reason"`
}

type compiledResult struct {
	docMeta
	Omitted []omissionJSON `json:"omitted"`
}

type offerJSON struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
	API   string `json:"api,omitempty"`
}

func marshalStep(step stepResponse) []byte {
	meta, err := json.Marshal(step)
	if err != nil {
		fallback, _ := json.Marshal(stepResponse{State: "error", Error: err.Error()})
		return encodeFrame(fallback, nil)
	}
	return encodeFrame(meta, step.Body)
}

func errorStep(err error) stepResponse {
	step := stepResponse{State: "error", Error: err.Error()}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		step.Code = rpcErr.Code
	}
	return step
}

func toHTTPHeader(m map[string][]string) http.Header {
	hdr := make(http.Header, len(m))
	for k, vs := range m {
		for _, v := range vs {
			hdr.Add(k, v)
		}
	}
	return hdr
}

func (e *Engine) addDoc(doc om.Document) docMeta {
	e.mu.Lock()
	e.nextDoc++
	id := e.nextDoc
	e.docs[id] = &docEntry{doc: doc}
	e.mu.Unlock()
	inputs := doc.Inputs
	if inputs == nil {
		inputs = []om.Input{}
	}
	return docMeta{
		Document: id, Title: doc.Title, Version: doc.Version,
		Description: doc.Description, Server: doc.Server, Inputs: inputs,
	}
}

func (e *Engine) getDoc(id uint64) (*docEntry, error) {
	e.mu.Lock()
	entry, ok := e.docs[id]
	e.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown document handle %d", id)
	}
	return entry, nil
}

func (e *Engine) wrapCompiled(compiled om.Compiled) compiledResult {
	omitted := make([]omissionJSON, len(compiled.Omitted))
	for i, o := range compiled.Omitted {
		omitted[i] = omissionJSON{Operation: o.Operation, Reason: o.Reason}
	}
	return compiledResult{docMeta: e.addDoc(compiled.Document), Omitted: omitted}
}

// Call executes an operation, returning a "done"/"error" step immediately for
// pure operations or a suspended step when an I/O operation needs the host.
func (e *Engine) Call(raw []byte) []byte { return e.exec(raw, e.dispatch) }

// Resume supplies a host HTTP response, stream chunk, ack, error, or cancellation for a suspended task.
func (e *Engine) Resume(raw []byte) []byte { return e.exec(raw, e.resume) }

func (e *Engine) exec(raw []byte, fn func(meta, data []byte) (stepResponse, error)) []byte {
	meta, data, err := decodeFrame(raw)
	if err == nil {
		var step stepResponse
		if step, err = fn(meta, data); err == nil {
			return marshalStep(step)
		}
	}
	return marshalStep(errorStep(err))
}

func (e *Engine) dispatch(meta, data []byte) (stepResponse, error) {
	var p callRequest
	if err := json.Unmarshal(meta, &p); err != nil {
		return stepResponse{}, fmt.Errorf("decode request: %w", err)
	}
	var entry *docEntry
	var err error
	switch p.Op {
	case "document_json", "document_tools", "document_tool", "call_tool", "handle_mcp":
		if entry, err = e.getDoc(p.Document); err != nil {
			return stepResponse{}, err
		}
	}

	switch p.Op {
	case "compile_openapi":
		var loc *url.URL
		if p.Location != "" {
			if loc, err = url.Parse(p.Location); err != nil {
				return stepResponse{}, fmt.Errorf("invalid location URL: %w", err)
			}
		}
		var tr http.RoundTripper
		if p.Fetch {
			tr = contextTransport{}
		}
		return e.startTask(nil, func(ctx context.Context, _ *task) (any, []byte, error) {
			compiled, err := om.Compile(ctx, om.OpenAPI{Data: data, Location: loc, Transport: tr})
			if err != nil {
				return nil, nil, err
			}
			return e.wrapCompiled(compiled), nil, nil
		}), nil

	case "compile_graphql":
		cred, err := p.Credential.toOM()
		if err != nil {
			return stepResponse{}, err
		}
		ops := make(map[string][]byte, len(p.Operations))
		for k, v := range p.Operations {
			ops[k] = []byte(v)
		}
		compiled, err := om.Compile(context.Background(), om.GraphQL{
			Endpoint: p.Endpoint, Schema: data, Operations: ops, Credential: cred,
		})
		if err != nil {
			return stepResponse{}, err
		}
		return stepResponse{State: "done", Result: e.wrapCompiled(compiled)}, nil

	case "load_document":
		var doc om.Document
		if err := json.Unmarshal(data, &doc); err != nil {
			return stepResponse{}, err
		}
		if p.Server != "" {
			doc.Server = p.Server
		}
		return stepResponse{State: "done", Result: e.addDoc(doc)}, nil

	case "document_json":
		model, err := json.Marshal(entry.doc)
		return stepResponse{State: "done", Body: model}, err

	case "document_tools":
		res, err := entry.doc.Tools(p.Cursor)
		return stepResponse{State: "done", Result: res}, err

	case "document_tool":
		tool, err := entry.doc.Tool(p.Name)
		return stepResponse{State: "done", Result: map[string]any{"tool": tool}}, err

	case "close_document":
		e.mu.Lock()
		delete(e.docs, p.Document)
		e.mu.Unlock()
		return stepResponse{State: "done", Result: map[string]any{}}, nil

	case "call_tool":
		caller, err := entry.getCaller()
		if err != nil {
			return stepResponse{}, err
		}
		return e.startTask(p.Inputs, func(ctx context.Context, _ *task) (any, []byte, error) {
			res, err := caller.Call(ctx, p.Name, p.Arguments)
			return res, nil, err
		}), nil

	case "handle_mcp":
		handler, err := entry.getHandler(p.Search)
		if err != nil {
			return stepResponse{}, err
		}
		hdr := toHTTPHeader(p.Headers)
		// events/stream and events/poll read the API's event stream, which a host reads to its end unless it streams.
		if !p.Stream {
			if method := mcpMethod(hdr, data); method == "events/stream" || method == "events/poll" {
				return stepResponse{}, fmt.Errorf("%s requires stream: true", method)
			}
		}
		method, path := cmp.Or(p.Method, http.MethodPost), cmp.Or(p.Path, "/mcp")
		return e.startTask(p.Inputs, func(ctx context.Context, t *task) (any, []byte, error) {
			httpReq, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(data))
			if err != nil {
				return nil, nil, err
			}
			httpReq.Header = hdr
			if p.Stream {
				w := &streamingResponseWriter{ResponseRecorder: httptest.NewRecorder(), ctx: ctx, task: t}
				handler.ServeHTTP(w, httpReq)
				if err := w.FlushError(); err != nil && !errors.Is(err, context.Canceled) {
					return nil, nil, err
				}
				return map[string]any{}, nil, nil
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httpReq)
			return map[string]any{"status": rec.Code, "headers": map[string][]string(rec.Header())}, rec.Body.Bytes(), nil
		}), nil

	case "introspect":
		cred, err := p.Credential.toOM()
		if err != nil {
			return stepResponse{}, err
		}
		return e.startTask(p.Inputs, func(ctx context.Context, _ *task) (any, []byte, error) {
			schema, err := om.Introspect(ctx, p.Endpoint, cred, contextLookup, contextTransport{})
			return nil, schema, err
		}), nil

	case "discover_offers":
		target, err := discover.ParseTarget(p.Target)
		if err != nil {
			return stepResponse{}, err
		}
		return e.startTask(nil, func(ctx context.Context, _ *task) (any, []byte, error) {
			offers := discover.Offers(ctx, contextTransport{}, target)
			out := make([]offerJSON, len(offers))
			for i, o := range offers {
				out[i] = offerJSON{URL: o.URL.String(), Title: o.Title}
				if o.API != nil {
					out[i].API = o.API.String()
				}
			}
			return map[string]any{"offers": out}, nil, nil
		}), nil

	case "discover_get":
		target, err := discover.ParseTarget(p.Target)
		if err != nil {
			return stepResponse{}, err
		}
		return e.startTask(nil, func(ctx context.Context, _ *task) (any, []byte, error) {
			spec, at, err := discover.Get(ctx, contextTransport{}, target)
			if err != nil {
				return nil, nil, err
			}
			return map[string]any{"url": at.String()}, spec, nil
		}), nil

	default:
		return stepResponse{}, fmt.Errorf("unknown op %q", p.Op)
	}
}

// --- Sans-I/O coroutine tasks ---

type taskOutcome struct {
	result any
	body   []byte
	err    error
}

type pendingStep struct {
	step  stepResponse
	reply chan resumeRequest
}

type task struct {
	ctx    context.Context
	cancel context.CancelFunc
	stepCh chan pendingStep
	doneCh chan taskOutcome
	reply  chan resumeRequest // guarded by Engine.mu; routes each Resume to the yielding goroutine
}

type timeoutError string

func (e timeoutError) Error() string { return string(e) }
func (e timeoutError) Timeout() bool { return true }

func resumeError(ctx context.Context, resp resumeRequest, ok bool) error {
	if !ok {
		return cmp.Or(ctx.Err(), context.Canceled)
	}
	if resp.Error == "" {
		return nil
	}
	if resp.Timeout {
		return timeoutError(resp.Error)
	}
	return errors.New(resp.Error)
}

func (t *task) yield(ctx context.Context, step stepResponse) (resumeRequest, bool) {
	reply := make(chan resumeRequest, 1)
	select {
	case t.stepCh <- pendingStep{step: step, reply: reply}:
	case <-ctx.Done():
		return resumeRequest{Cancel: true}, false
	}
	select {
	case resp := <-reply:
		return resp, !resp.Cancel
	case <-ctx.Done():
		return resumeRequest{Cancel: true}, false
	}
}

func (t *task) roundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	msg := httpRequestMsg{
		Method:  req.Method,
		URL:     req.URL.String(),
		Headers: req.Header.Clone(),
		Stream:  req.Header.Get("Accept") == core.EventStream,
	}
	if deadline, ok := req.Context().Deadline(); ok {
		msg.Deadline = deadline.UnixMilli()
	}
	resp, ok := t.yield(req.Context(), stepResponse{State: "http", Request: &msg, Body: body})
	if err := resumeError(req.Context(), resp, ok); err != nil {
		return nil, err
	}
	var respBody io.ReadCloser = io.NopCloser(bytes.NewReader(resp.Body))
	contentLength := int64(len(resp.Body))
	if resp.More {
		respBody = &streamBody{task: t, ctx: req.Context(), buf: resp.Body}
		contentLength = -1
	}
	return &http.Response{
		StatusCode:    resp.Status,
		Status:        fmt.Sprintf("%d %s", resp.Status, http.StatusText(resp.Status)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        toHTTPHeader(resp.Headers),
		Body:          respBody,
		ContentLength: contentLength,
		Request:       req,
	}, nil
}

type streamBody struct {
	task *task
	ctx  context.Context
	buf  []byte
	eof  bool
}

func (b *streamBody) Read(p []byte) (int, error) {
	for {
		if len(b.buf) > 0 {
			n := copy(p, b.buf)
			b.buf = b.buf[n:]
			return n, nil
		}
		if b.eof {
			return 0, io.EOF
		}
		resp, ok := b.task.yield(b.ctx, stepResponse{State: "http_read"})
		if err := resumeError(b.ctx, resp, ok); err != nil {
			b.eof = true
			return 0, err
		}
		b.buf, b.eof = resp.Body, !resp.More
	}
}

func (b *streamBody) Close() error {
	b.eof, b.buf = true, nil
	return nil
}

func (e *Engine) startTask(inputs map[string]string, fn func(context.Context, *task) (any, []byte, error)) stepResponse {
	ctx, cancel := context.WithCancel(context.Background())
	t := &task{ctx: ctx, cancel: cancel, stepCh: make(chan pendingStep), doneCh: make(chan taskOutcome, 1)}
	e.mu.Lock()
	e.nextTsk++
	id := e.nextTsk
	e.tasks[id] = t
	e.mu.Unlock()

	go func() {
		defer t.cancel()
		runCtx := context.WithValue(t.ctx, taskKey{}, t)
		if inputs != nil {
			runCtx = context.WithValue(runCtx, inputsKey{}, inputs)
		}
		res, body, err := fn(runCtx, t)
		t.doneCh <- taskOutcome{result: res, body: body, err: err}
	}()
	return e.awaitStep(id, t)
}

func (e *Engine) resume(meta, data []byte) (stepResponse, error) {
	var req resumeRequest
	if err := json.Unmarshal(meta, &req); err != nil {
		return stepResponse{}, fmt.Errorf("decode request: %w", err)
	}
	req.Body = data
	e.mu.Lock()
	t, ok := e.tasks[req.Task]
	var reply chan resumeRequest
	if ok {
		reply, t.reply = t.reply, nil
		if req.Cancel {
			delete(e.tasks, req.Task)
		}
	}
	e.mu.Unlock()
	if !ok {
		return stepResponse{}, fmt.Errorf("unknown task %d", req.Task)
	}
	if req.Cancel {
		t.cancel()
		<-t.doneCh
		return stepResponse{}, context.Canceled
	}
	if reply != nil {
		reply <- req
	}
	return e.awaitStep(req.Task, t), nil
}

func (e *Engine) awaitStep(id uint64, t *task) stepResponse {
	select {
	case next := <-t.stepCh:
		e.mu.Lock()
		t.reply = next.reply
		e.mu.Unlock()
		next.step.Task = id
		return next.step
	case out := <-t.doneCh:
		e.mu.Lock()
		delete(e.tasks, id)
		e.mu.Unlock()
		if out.err != nil {
			return errorStep(out.err)
		}
		return stepResponse{State: "done", Result: out.result, Body: out.body}
	}
}

type streamingResponseWriter struct {
	*httptest.ResponseRecorder
	ctx      context.Context
	task     *task
	sentHead bool
}

func (w *streamingResponseWriter) Flush() { _ = w.FlushError() }

func (w *streamingResponseWriter) FlushError() error {
	if w.sentHead && w.Body.Len() == 0 {
		return nil
	}
	step := stepResponse{State: "write"}
	if !w.sentHead {
		step.Status = w.Code
		step.Headers = w.Header().Clone()
		w.sentHead = true
	}
	if w.Body.Len() > 0 {
		step.Body = bytes.Clone(w.Body.Bytes())
		w.Body.Reset()
	}
	if _, ok := w.task.yield(w.ctx, step); !ok {
		return context.Canceled
	}
	return nil
}
