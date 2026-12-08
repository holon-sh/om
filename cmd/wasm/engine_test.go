package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func decodeStep(t *testing.T, raw []byte) stepResponse {
	t.Helper()
	meta, body, err := decodeFrame(raw)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	var step stepResponse
	if err := json.Unmarshal(meta, &step); err != nil {
		t.Fatalf("decode step: %v", err)
	}
	step.Body = body
	return step
}

func callStep(t *testing.T, e *Engine, req any, body []byte) stepResponse {
	t.Helper()
	meta, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return decodeStep(t, e.Call(encodeFrame(meta, body)))
}

func resumeStep(t *testing.T, e *Engine, req resumeRequest) stepResponse {
	t.Helper()
	meta, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return decodeStep(t, e.Resume(encodeFrame(meta, req.Body)))
}

func TestABIDocumentLifecycleAndCall(t *testing.T) {
	fixture, err := os.ReadFile("../../testdata/widgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine()

	compiled := callStep(t, e, map[string]any{"op": "compile_openapi"}, fixture)
	if compiled.State != "done" {
		t.Fatalf("compile_openapi: %+v", compiled)
	}
	origID := uint64(compiled.Result.(map[string]any)["document"].(float64))

	dumped := callStep(t, e, map[string]any{"op": "document_json", "document": origID}, nil)
	if dumped.State != "done" || len(dumped.Body) == 0 {
		t.Fatalf("document_json: %+v", dumped)
	}
	reloaded := callStep(t, e, map[string]any{
		"op": "load_document", "server": "https://override.example.test/api",
	}, dumped.Body)
	if reloaded.State != "done" {
		t.Fatalf("load_document: %+v", reloaded)
	}
	docID := uint64(reloaded.Result.(map[string]any)["document"].(float64))

	step := callStep(t, e, map[string]any{
		"op": "call_tool", "document": docID, "name": "_constructor",
		"arguments": map[string]any{"id": "abc"}, "inputs": map[string]string{"OM_WIDGET_KEY": "k"},
	}, nil)
	if step.State != "http" || step.Request == nil || step.Request.URL != "https://override.example.test/api/widgets/abc" || step.Request.Deadline == 0 {
		t.Fatalf("expected http step with a deadline to overridden server, got %+v", step)
	}
	if done := resumeStep(t, e, resumeRequest{
		Task: step.Task, Status: 200, Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: []byte(`"ok"`),
	}); done.State != "done" {
		t.Fatalf("expected done after resume, got %+v", done)
	}

	if closed := callStep(t, e, map[string]any{"op": "close_document", "document": docID}, nil); closed.State != "done" {
		t.Fatalf("close_document: %+v", closed)
	}
	if after := callStep(t, e, map[string]any{"op": "document_tools", "document": docID}, nil); after.State != "error" {
		t.Fatalf("expected error after close_document, got %+v", after)
	}
}

func TestABITaskCancelRejectsSubsequentResume(t *testing.T) {
	e := NewEngine()
	step := callStep(t, e, map[string]any{"op": "discover_get", "target": "https://api.example.test/openapi.yaml"}, nil)
	if step.State != "http" || step.Task == 0 {
		t.Fatalf("expected http step, got %+v", step)
	}
	if canceled := resumeStep(t, e, resumeRequest{Task: step.Task, Cancel: true}); canceled.State != "error" {
		t.Fatalf("expected error on cancel, got %+v", canceled)
	}
	if again := resumeStep(t, e, resumeRequest{Task: step.Task, Status: 200}); again.State != "error" {
		t.Fatalf("expected unknown task error after cancel, got %+v", again)
	}
}

var eventsSpec = []byte(`{"openapi":"3.2.0","info":{"title":"Events","version":"1"},"servers":[{"url":"https://events.example.test"}],"paths":{"/ping":{"get":{"operationId":"ping","responses":{"200":{"description":"ok"}}}},"/updates":{"get":{"operationId":"updates","responses":{"200":{"description":"stream","content":{"text/event-stream":{"itemSchema":{"type":"object","properties":{"data":{"contentMediaType":"application/json","contentSchema":{"type":"object"}}}}}}}}}}}}`)

func compileEvents(t *testing.T, e *Engine) uint64 {
	t.Helper()
	compiled := callStep(t, e, map[string]any{"op": "compile_openapi"}, eventsSpec)
	if compiled.State != "done" {
		t.Fatalf("compile_openapi: %+v", compiled)
	}
	return uint64(compiled.Result.(map[string]any)["document"].(float64))
}

func eventsRequest(method, params string) (map[string][]string, []byte) {
	return map[string][]string{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json, text/event-stream"},
		"MCP-Protocol-Version": {"2026-07-28"},
		"Mcp-Method":           {method},
		"Mcp-Name":             {"updates"},
	}, []byte(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"updates","arguments":{}` + params + `}}`)
}

func TestABIHandleMCPStreamingEvents(t *testing.T) {
	e := NewEngine()
	docID := compileEvents(t, e)
	headers, streamBody := eventsRequest("events/stream", "")

	// Non-streaming handle_mcp refuses events/stream immediately.
	if refused := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp", "headers": headers,
	}, streamBody); refused.State != "error" {
		t.Fatalf("expected error for non-streaming events/stream, got %+v", refused)
	}

	step := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp",
		"headers": headers, "stream": true,
	}, streamBody)
	if step.State != "http" || step.Request == nil || !step.Request.Stream {
		t.Fatalf("expected a streamed upstream request, got %+v", step)
	}
	for _, exchange := range []struct {
		resume resumeRequest
		state  string
		status int
		body   string
	}{
		{resumeRequest{Status: 200, Headers: map[string][]string{"Content-Type": {"text/event-stream"}}, More: true}, "write", 200, "notifications/events/active"},
		{resumeRequest{}, "http_read", 0, ""},
		{resumeRequest{Body: []byte("id: 1\ndata: {\"msg\":\"hi\"}\n\n"), More: true}, "write", 0, "hi"},
		{resumeRequest{}, "http_read", 0, ""},
		{resumeRequest{}, "write", 0, `"resultType":"complete"`},
		{resumeRequest{}, "done", 0, ""},
	} {
		exchange.resume.Task = step.Task
		step = resumeStep(t, e, exchange.resume)
		if step.State != exchange.state || step.Status != exchange.status || !strings.Contains(string(step.Body), exchange.body) {
			t.Fatalf("expected %s %d with %q, got %+v (%s)", exchange.state, exchange.status, exchange.body, step, step.Body)
		}
	}
}

func TestABIHandleMCPPollEvents(t *testing.T) {
	e := NewEngine()
	docID := compileEvents(t, e)
	headers, pollBody := eventsRequest("events/poll", `,"cursor":"1000:0"`)

	if refused := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp", "headers": headers,
	}, pollBody); refused.State != "error" || refused.Error != "events/poll requires stream: true" {
		t.Fatalf("a non-streaming events/poll, which a host would read the API's stream to its end for: %+v", refused)
	}

	step := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp", "headers": headers, "stream": true,
	}, pollBody)
	if step.State != "http" || step.Request == nil || !step.Request.Stream || step.Request.Deadline == 0 ||
		step.Request.Headers["Last-Event-Id"][0] != "0" {
		t.Fatalf("expected a streamed upstream request with a deadline, resuming after the cursor, got %+v", step.Request)
	}
	for _, exchange := range []struct {
		resume resumeRequest
		state  string
		status int
		body   string
	}{
		{resumeRequest{Status: 200, Headers: map[string][]string{"Content-Type": {"text/event-stream"}}, More: true}, "http_read", 0, ""},
		{resumeRequest{Body: []byte("id: 1\ndata: {\"msg\":\"hi\"}\n\n"), More: true}, "http_read", 0, ""},
		{resumeRequest{}, "write", 200, `"hasMore":false`},
		{resumeRequest{}, "done", 0, ""},
	} {
		exchange.resume.Task = step.Task
		step = resumeStep(t, e, exchange.resume)
		if step.State != exchange.state || step.Status != exchange.status || !strings.Contains(string(step.Body), exchange.body) {
			t.Fatalf("expected %s %d with %q, got %+v (%s)", exchange.state, exchange.status, exchange.body, step, step.Body)
		}
		if step.State == "write" && (!strings.Contains(string(step.Body), `\"hi\"`) || !strings.Contains(string(step.Body), `:1"`)) {
			t.Fatalf("the poll's events and cursor: %s", step.Body)
		}
	}
}
