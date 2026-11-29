package om_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/holon-sh/om"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHandler(t *testing.T) {
	upstreamCalls := make(chan *http.Request, 8)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contents, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		captured := r.Clone(r.Context())
		captured.Body = io.NopCloser(bytes.NewReader(contents))
		upstreamCalls <- captured
		if strings.HasSuffix(r.URL.Path, "/redirect") {
			http.Redirect(w, r, "/v1/widgets/elsewhere", http.StatusFound)
			return
		}
		fmt.Fprint(w, "widget")
	}))
	defer upstream.Close()
	fixture, err := os.ReadFile("testdata/widgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fixture = bytes.Replace(fixture, []byte(`  - url: https://{region}.example.test/v1
    variables:
      region:
        default: us
        enum: [us, eu]
`), []byte("  - url: "+upstream.URL+"/{version}\n    variables:\n      version: {default: v1}\n"), 1)
	fixture = bytes.Replace(fixture, []byte("      operationId: constructor\n"),
		[]byte("      operationId: constructor\n      description: "+strings.Repeat("w", 256<<10)+"\n"), 1)
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: fixture})
	if err != nil {
		t.Fatal(err)
	}
	model, err := json.Marshal(compiled.Document)
	if err != nil {
		t.Fatal(err)
	}
	var document om.Document
	if err := json.Unmarshal(model, &document); err != nil {
		t.Fatal(err)
	}
	if again, err := json.Marshal(document); err != nil || !bytes.Equal(again, model) || !bytes.HasPrefix(model, []byte(`{"openapi":1,"title":`)) {
		t.Fatalf("an OpenAPI model did not round-trip as OpenAPI format 1: %v", err)
	}
	lookup := func(_ context.Context, name string) (string, bool) { return "test-key", name == "OM_WIDGET_KEY" }
	const shaped = `{"openapi":%d,"title":"T","version":"1","server":"https://t.test","inputs":[],"operations":[{"name":"a","method":"GET","inputSchema":{"type":"object"},%s}]}`
	oauth2, inBody := `"path":"/","security":[{"kind":"oauth2"}]`, `"path":"/","parameters":[{"name":"id","in":"body"}]`
	for _, unserved := range []string{fmt.Sprintf(shaped, 2, oauth2), `{"om":2,"operations":[{"name":"a"}]}`} {
		var stored om.Document
		if err := json.Unmarshal([]byte(unserved), &stored); err != nil {
			t.Fatalf("a model of another format failed to decode, hiding the refusal: %s: %v", unserved, err)
		}
		if _, err := stored.Handler(lookup, upstream.Client().Transport); err == nil {
			t.Fatalf("served a model this version does not know: %s", unserved)
		}
		if _, err := stored.Tools(""); err == nil {
			t.Fatalf("listed a model this version does not know: %s", unserved)
		}
		if _, err := stored.Tool("a"); err == nil {
			t.Fatalf("described a tool of a model this version does not know: %s", unserved)
		}
		if _, err := json.Marshal(stored); err == nil {
			t.Fatalf("encoded a model this version does not know: %s", unserved)
		}
	}
	if err := json.Unmarshal([]byte(fmt.Sprintf(shaped, 1, `"path":"/"`)), &om.Document{}); err != nil {
		t.Fatalf("an operation this version serves failed to decode: %v", err)
	}
	for _, unsendable := range []string{oauth2, inBody, `"path":"@evil.test/x"`} {
		if err := json.Unmarshal([]byte(fmt.Sprintf(shaped, 1, unsendable)), &om.Document{}); err == nil {
			t.Fatalf("decoded an operation this version cannot serve: %s", unsendable)
		}
	}
	session, endpoint := connect(t, document, lookup, upstream.Client().Transport)

	page, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Tools) != 1 || page.NextCursor == "" {
		t.Fatalf("a page of tools/list went past 256 KiB of tool definitions: %d tools", len(page.Tools))
	}
	if _, err := session.ListTools(t.Context(), &mcp.ListToolsParams{Cursor: "unknown"}); err == nil {
		t.Fatal("tools/list accepted a cursor it never issued")
	}
	var tools []*mcp.Tool
	for tool, err := range session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, tool)
	}
	if len(tools) != 2 || tools[0].Name != "_constructor" || tools[1].Name != "update-widget" || !tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tools/list: %+v", tools)
	}
	schema, err := json.Marshal(tools[0].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(schema, []byte(`"description":"Widget identifier"`)) {
		t.Fatalf("parameter description did not reach the MCP schema: %s", schema)
	}
	if !bytes.Contains(schema, []byte(`"exclusiveMinimum":0`)) {
		t.Fatalf("OpenAPI 3.0 bounds did not reach the MCP schema: %s", schema)
	}
	asJSON := func(value any) (decoded any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err == nil {
			err = json.Unmarshal(data, &decoded)
		}
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	for _, listed := range tools {
		if tool, err := document.Tool(listed.Name); err != nil || !reflect.DeepEqual(asJSON(tool), asJSON(listed)) {
			t.Fatalf("Tool(%q) is not the tool tools/list shows: %v", listed.Name, err)
		}
	}
	if tool, err := document.Tool("missing"); tool != nil || err != nil {
		t.Fatalf("Tool found a tool the document does not have: %+v, %v", tool, err)
	}

	call := func(name string, arguments map[string]any) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	callWidget := func(id string, min any) *mcp.CallToolResult {
		t.Helper()
		return call("_constructor", map[string]any{"id": id, "filter": map[string]any{"min": min, "category": nil}})
	}
	if result := callWidget("a/b", json.Number("2e6")); result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != "widget" {
		t.Fatalf("tools/call: %+v", result)
	}
	select {
	case request := <-upstreamCalls:
		if request.Method != "GET" || request.URL.EscapedPath() != "/v1/widgets/a%2Fb" ||
			request.URL.Query().Get("filter[min]") != "2000000" || request.Header.Get("X-Widget-Key") != "test-key" {
			t.Fatalf("incorrect upstream request: %s %s", request.Method, request.URL)
		}
	default:
		t.Fatal("successful tool call made no upstream request")
	}
	if result := callWidget("A1", 2); !result.IsError || len(upstreamCalls) != 0 {
		t.Fatalf("pattern violation reached the upstream: %+v", result)
	}
	if result := call("update-widget", map[string]any{"id": "a", "body": map[string]string{"name": "next"}}); result.IsError {
		t.Fatalf("JSON body rejected: %+v", result)
	}
	select {
	case request := <-upstreamCalls:
		body, err := io.ReadAll(request.Body)
		if err != nil || request.Method != "POST" || string(body) != `{"name":"next"}` ||
			request.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("incorrect upstream JSON request: %s %s: %v", request.Method, body, err)
		}
	default:
		t.Fatal("successful update made no upstream request")
	}
	if result := callWidget("redirect", 1); !result.IsError || len(upstreamCalls) != 1 {
		t.Fatalf("upstream redirect was followed or accepted: %+v", result)
	}

	wire, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{`+
		`"name":"update-widget","arguments":{"id":"a","body":{"name":"next"}},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",`+
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	wire.Header = http.Header{
		"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"},
		"Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {"tools/call"}, "Mcp-Name": {"update-widget"},
	}
	response, err := http.DefaultClient.Do(wire)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct{ Result struct{ ResultType string } }
	err = json.NewDecoder(response.Body).Decode(&reply)
	_ = response.Body.Close()
	if err != nil || reply.Result.ResultType != "complete" {
		t.Fatalf("a 2026-07-28 tools/call result went out with resultType %q: %v", reply.Result.ResultType, err)
	}

	late, _ := connect(t, document, lookup, timedOut{})
	result, err := late.CallTool(t.Context(), &mcp.CallToolParams{Name: "update-widget", Arguments: map[string]any{"id": "a", "body": map[string]string{"name": "next"}}})
	if err != nil || !result.IsError || result.Content[0].(*mcp.TextContent).Text != "The upstream API did not answer in time." {
		t.Fatalf("a call that ran out of time: %+v, %v", result, err)
	}
}

// connect serves document with Handler at endpoint and is an MCP client session with it, closed when the test ends.
func connect(t *testing.T, document om.Document, lookup func(context.Context, string) (string, bool), transport http.RoundTripper) (session *mcp.ClientSession, endpoint string) {
	t.Helper()
	handler, err := document.Handler(lookup, transport)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	session, err = mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session, server.URL
}

// timedOut is a transport whose every exchange runs out of time, as a host's response-header timeout ends one.
type timedOut struct{}

func (timedOut) RoundTrip(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded }
