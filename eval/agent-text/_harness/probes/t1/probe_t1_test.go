package om_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holon-sh/om"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type probeRequestless struct{ contentType, body string }

func (p probeRequestless) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {p.contentType}}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

func probeCall(t *testing.T, declared string, transport http.RoundTripper, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(strings.Replace(`{
		"openapi": "3.1.0", "info": {"title": "Files", "version": "1"},
		"servers": [{"url": "https://api.example.com/v1"}],
		"paths": {"/files/{id}": {"get": {"operationId": "file",
			"parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}, {"name": "q", "in": "query", "schema": {"type": "string"}}],
			"responses": {"200": {"description": "ok", "content": {"DECLARED": {}}}}}}}
	}`, "DECLARED", declared, 1))})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := compiled.Document.Handler(nil, transport)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "probe", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "file", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	return result
}

// P1: a JSON answer from a transport that leaves Response.Request nil is returned.
func TestProbeT1JSONWithoutRequest(t *testing.T) {
	result := probeCall(t, "application/json", probeRequestless{"application/json", `{"ok":true}`}, map[string]any{"id": "7"})
	if result.IsError {
		t.Fatalf("result is an error: %+v", result.Content)
	}
}

// P3: a binary answer is an embedded resource named by the URL that was sent, without its query.
func TestProbeT1BinaryURIWithoutRequest(t *testing.T) {
	result := probeCall(t, "application/pdf", probeRequestless{"application/pdf", "%PDF-1.7\n\xe2\xe3\xcf\xd3"}, map[string]any{"id": "7", "q": "x"})
	if result.IsError || len(result.Content) != 1 {
		t.Fatalf("result: %+v", result.Content)
	}
	resource, ok := result.Content[0].(*mcp.EmbeddedResource)
	if !ok {
		t.Fatalf("content %T, want an embedded resource", result.Content[0])
	}
	if got, want := resource.Resource.URI, "https://api.example.com/v1/files/7"; got != want {
		t.Fatalf("URI %q, want %q", got, want)
	}
}
