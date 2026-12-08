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

	// Non-streaming handle_mcp refuses events/stream immediately.
	if refused := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp", "headers": headers,
	}, streamBody); refused.State != "error" {
		t.Fatalf("expected error for non-streaming events/stream, got %+v", refused)
	}

	// Streaming handle_mcp pulls upstream chunks and yields writes before upstream EOF.
	chunks := [][]byte{[]byte("id: 1\ndata: {\"msg\":\"hi\"}\n\n")}
	var writes []string
	var status int
	var gotStreamReq, sentEOF, wroteBeforeEOF bool

	step := callStep(t, e, map[string]any{
		"op": "handle_mcp", "document": docID, "method": "POST", "path": "/mcp",
		"headers": headers, "stream": true,
	}, streamBody)
	for step.State != "done" {
		switch step.State {
		case "http":
			gotStreamReq = step.Request != nil && step.Request.Stream
			step = resumeStep(t, e, resumeRequest{
				Task: step.Task, Status: 200, Headers: map[string][]string{"Content-Type": {"text/event-stream"}}, More: true,
			})
		case "http_read":
			if len(chunks) > 0 {
				next := chunks[0]
				chunks = chunks[1:]
				step = resumeStep(t, e, resumeRequest{Task: step.Task, Body: next, More: true})
			} else {
				sentEOF = true
				step = resumeStep(t, e, resumeRequest{Task: step.Task, More: false})
			}
		case "write":
			if status == 0 {
				status = step.Status
			}
			if !sentEOF {
				wroteBeforeEOF = true
			}
			writes = append(writes, string(step.Body))
			step = resumeStep(t, e, resumeRequest{Task: step.Task})
		default:
			t.Fatalf("unexpected step: %+v", step)
		}
	}
	if !gotStreamReq || status != 200 || !wroteBeforeEOF {
		t.Fatalf("got stream=%v status=%d wroteBeforeEOF=%v", gotStreamReq, status, wroteBeforeEOF)
	}
	if joined := strings.Join(writes, ""); !strings.Contains(joined, "hi") {
		t.Fatalf("expected upstream event payload in streamed writes, got: %s", joined)
	}
}
