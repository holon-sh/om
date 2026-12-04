package om_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holon-sh/om"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// probeSend calls the one operation of an API secured by scheme, with values as the host's inputs, and returns the
// Authorization or X-Key header the API received, or the tool error's text.
func probeSend(t *testing.T, scheme string, values map[string]string) (sent string, refused string) {
	t.Helper()
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(fmt.Sprintf(`openapi: 3.1.0
info: {title: Test, version: '1'}
servers: [{url: 'https://api.example.test'}]
security: [{sign-in: []}]
paths:
  /me: {get: {operationId: me, responses: {'200': {description: ok, content: {text/plain: {}}}}}}
components:
  securitySchemes:
    sign-in: %s
`, scheme))})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, r.Header.Get("Authorization")+r.Header.Get("X-Key"))
	}))
	t.Cleanup(upstream.Close)
	document := compiled.Document
	document.Server = upstream.URL
	handler, err := document.Handler(func(_ context.Context, name string) (string, bool) {
		value, set := values[name]
		return value, set
	}, upstream.Client().Transport)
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
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "me"})
	if err != nil {
		t.Fatal(err)
	}
	text := result.Content[0].(*mcp.TextContent).Text
	if result.IsError {
		return "", text
	}
	return text, ""
}

const probeBasic = `{type: http, scheme: basic}`

// P1: a basic password that is set but empty is sent.
func TestProbeT2EmptyPasswordSent(t *testing.T) {
	sent, refused := probeSend(t, probeBasic, map[string]string{"OM_SIGN_IN_USERNAME": "key", "OM_SIGN_IN_PASSWORD": ""})
	if sent != "Basic a2V5Og==" {
		t.Fatalf("sent %q, refused %q; want Basic a2V5Og==", sent, refused)
	}
}

// P2: a basic password that is not set is refused, naming it.
func TestProbeT2UnsetPasswordRefused(t *testing.T) {
	sent, refused := probeSend(t, probeBasic, map[string]string{"OM_SIGN_IN_USERNAME": "key"})
	if sent != "" || !strings.Contains(refused, "OM_SIGN_IN_PASSWORD") {
		t.Fatalf("sent %q, refused %q; want a refusal naming OM_SIGN_IN_PASSWORD", sent, refused)
	}
}

// P3: an empty basic username is still refused.
func TestProbeT2EmptyUsernameRefused(t *testing.T) {
	sent, refused := probeSend(t, probeBasic, map[string]string{"OM_SIGN_IN_USERNAME": "", "OM_SIGN_IN_PASSWORD": "pw"})
	if sent != "" || !strings.Contains(refused, "OM_SIGN_IN_USERNAME") {
		t.Fatalf("sent %q, refused %q; want a refusal naming OM_SIGN_IN_USERNAME", sent, refused)
	}
}

// P4: an empty bearer token is still refused.
func TestProbeT2EmptyBearerRefused(t *testing.T) {
	sent, refused := probeSend(t, `{type: http, scheme: bearer}`, map[string]string{"OM_SIGN_IN": ""})
	if sent != "" || !strings.Contains(refused, "OM_SIGN_IN") {
		t.Fatalf("sent %q, refused %q; want a refusal", sent, refused)
	}
}

// P5: an empty API key is still refused.
func TestProbeT2EmptyAPIKeyRefused(t *testing.T) {
	sent, refused := probeSend(t, `{type: apiKey, in: header, name: X-Key}`, map[string]string{"OM_SIGN_IN": ""})
	if sent != "" || !strings.Contains(refused, "OM_SIGN_IN") {
		t.Fatalf("sent %q, refused %q; want a refusal", sent, refused)
	}
}
