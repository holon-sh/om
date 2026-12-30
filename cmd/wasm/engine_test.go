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

func compileSpec(t *testing.T, e *Engine, name string) uint64 {
	t.Helper()
	data, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	compiled := callStep(t, e, map[string]any{"op": "compile_openapi"}, data)
	if compiled.State != "done" {
		t.Fatalf("compile_openapi: %+v", compiled)
	}
	return uint64(compiled.Result.(map[string]any)["document"].(float64))
}

func mcpHeaders(version string, extra ...string) map[string][]string {
	h := map[string][]string{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json, text/event-stream"},
		"MCP-Protocol-Version": {version},
	}
	for i := 0; i+1 < len(extra); i += 2 {
		h[extra[i]] = []string{extra[i+1]}
	}
	return h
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

func TestABIHandleMCPStreamingEvents(t *testing.T) {
	e := NewEngine()
	docID := compileSpec(t, e, "events.yaml")

	streamBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"updates","arguments":{}}}`)
	headers := mcpHeaders("2026-07-28", "Mcp-Method", "events/stream", "Mcp-Name", "updates")

	// Non-streaming handle_mcp refuses what reads the API's event stream immediately (via header or legacy JSON-RPC body).
	for _, method := range []string{"events/stream", "events/poll"} {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"name":"updates","arguments":{}}}`)
		for _, hdrs := range []map[string][]string{{"Mcp-Method": {method}}, {"MCP-Protocol-Version": {"2025-11-25"}}} {
			if refused := callStep(t, e, map[string]any{
				"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp", "headers": hdrs,
			}, body); refused.State != "error" {
				t.Fatalf("expected error for non-streaming %s, got %+v", method, refused)
			}
		}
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
		{resumeRequest{Body: []byte("data: {\"msg\":\"hi\"}\r"), More: true}, "http_read", 0, ""},
		{resumeRequest{Body: []byte("\nid: 1\r\r\n"), More: true}, "write", 0, `hi\"}","id":"1"}`},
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

func TestABIHandleMCPLegacy(t *testing.T) {
	e := NewEngine()
	docID := compileSpec(t, e, "widgets.yaml")
	hdrs := mcpHeaders("2025-11-25")

	// Legacy 2025 client tools/call reaches upstream and returns the tool result.
	step := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp",
		"headers": hdrs, "inputs": map[string]string{"OM_X_WIDGET_KEY": "secret"},
	}, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"_constructor","arguments":{"id":"abc"}}}`))
	if step.State != "http" || step.Request == nil || step.Request.URL != "https://us.example.test/v1/widgets/abc" || step.Request.Deadline == 0 {
		t.Fatalf("expected upstream http step with a deadline, got %+v", step)
	}
	done := resumeStep(t, e, resumeRequest{
		Task: step.Task, Status: 200, Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: []byte(`42`),
	})
	if done.State != "done" || int(done.Result.(map[string]any)["status"].(float64)) != 200 || !strings.Contains(string(done.Body), `"text":"42"`) {
		t.Fatalf("unexpected tools/call response: %+v (%s)", done, done.Body)
	}
}
