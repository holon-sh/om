package main

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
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
		"arguments": map[string]any{"id": "abc"}, "inputs": map[string]string{"OM_X_WIDGET_KEY": "k"},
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

func TestABIHandleMCPStreamingEvents(t *testing.T) {
	spec := []byte(`{"openapi":"3.2.0","info":{"title":"Events","version":"1"},"servers":[{"url":"https://events.example.test"}],"paths":{"/ping":{"get":{"operationId":"ping","responses":{"200":{"description":"ok"}}}},"/updates":{"get":{"operationId":"updates","responses":{"200":{"description":"stream","content":{"text/event-stream":{"itemSchema":{"type":"object","properties":{"data":{"contentMediaType":"application/json","contentSchema":{"type":"object"}}}}}}}}}}}}`)
	e := NewEngine()
	compiled := callStep(t, e, map[string]any{"op": "compile_openapi"}, spec)
	if compiled.State != "done" {
		t.Fatalf("compile_openapi: %+v", compiled)
	}
	docID := uint64(compiled.Result.(map[string]any)["document"].(float64))

	streamBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"updates","arguments":{}}}`)
	headers := map[string][]string{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json, text/event-stream"},
		"MCP-Protocol-Version": {"2026-07-28"},
		"Mcp-Method":           {"events/stream"},
		"Mcp-Name":             {"updates"},
	}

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

func TestABIHandleMCPLegacyAndSearch(t *testing.T) {
	fixture, err := os.ReadFile("../../testdata/widgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine()
	compiled := callStep(t, e, map[string]any{"op": "compile_openapi"}, fixture)
	if compiled.State != "done" {
		t.Fatalf("compile_openapi: %+v", compiled)
	}
	docID := uint64(compiled.Result.(map[string]any)["document"].(float64))
	hdrs := map[string][]string{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json, text/event-stream"},
		"MCP-Protocol-Version": {"2025-11-25"},
	}

	// Legacy 2025 client tools/call reaches upstream and returns the tool result.
	step := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp",
		"headers": hdrs, "inputs": map[string]string{"OM_X_WIDGET_KEY": "secret"},
	}, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"_constructor","arguments":{"id":"abc"}}}`))
	if step.State != "http" || step.Request == nil || step.Request.URL != "https://us.example.test/v1/widgets/abc" {
		t.Fatalf("expected upstream http step, got %+v", step)
	}
	done := resumeStep(t, e, resumeRequest{
		Task: step.Task, Status: 200, Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: []byte(`42`),
	})
	if done.State != "done" || int(done.Result.(map[string]any)["status"].(float64)) != 200 || !strings.Contains(string(done.Body), `"text":"42"`) {
		t.Fatalf("unexpected tools/call response: %+v (%s)", done, done.Body)
	}

	// search: true exposes search/describe/call; default (search: false) keeps direct tool listing.
	listTools := func(search bool) []string {
		t.Helper()
		resp := callStep(t, e, map[string]any{
			"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp", "headers": hdrs, "search": search,
		}, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
		var out struct {
			Result struct {
				Tools []struct{ Name string }
			}
		}
		if resp.State != "done" || json.Unmarshal(resp.Body, &out) != nil {
			t.Fatalf("tools/list (search=%v): %+v (%s)", search, resp, resp.Body)
		}
		names := make([]string, len(out.Result.Tools))
		for i, tool := range out.Result.Tools {
			names[i] = tool.Name
		}
		return names
	}
	if got := listTools(true); !reflect.DeepEqual(got, []string{"call", "describe", "search"}) {
		t.Fatalf("search=true listed %v", got)
	}
	if got := listTools(false); !slices.Contains(got, "_constructor") {
		t.Fatalf("search=false listed %v, want _constructor", got)
	}
}
