package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/holon-sh/om"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestCompileURL compiles the URL of an API whose host publishes site, by path: an API catalog's JSON, or the name of
// the one tool of an OpenAPI document.
func TestCompileURL(t *testing.T) {
	const orders = `{"anchor": "https://api.example.com/apis/orders", "service-desc": [{"href": "/orders.json", "title": "Orders"}]}`
	const billing = `{"anchor": "https://api.example.com/apis/billing", "service-desc": [{"href": "/billing.json"}]}`
	const catalog = "/.well-known/api-catalog"
	document := func(tool string) string {
		return `{"openapi": "3.1.1", "info": {"title": "T", "version": "1"}, "servers": [{"url": "/"}],
			"paths": {"/": {"get": {"operationId": "` + tool + `"}}}}`
	}
	several := map[string]string{
		catalog:        `{"linkset": [` + orders + `, ` + billing + `]}`,
		"/orders.json": document("orders"), "/billing.json": document("billing"),
	}
	for _, test := range []struct {
		name, target string
		site         map[string]string
		tool         string   // the tool compiled, or none when the target is refused
		says         []string // the URLs and titles a refusal names
	}{
		{"The target itself", "https://api.example.com/spec", map[string]string{"/spec": document("own")}, "own", nil},
		{"A document discovery does not recognise", "https://api.example.com/spec",
			map[string]string{"/spec": `{"x-first": 1, ` + strings.TrimPrefix(document("own"), "{")}, "own", nil},
		{"The API that is the target, ignoring case and a trailing slash", "HTTPS://API.example.com/apis/billing/", several, "billing", nil},
		{"The only offer", "https://api.example.com", map[string]string{
			catalog: `{"linkset": [` + orders + `]}`, "/orders.json": document("orders")}, "orders", nil},
		{"Several, none for the target", "https://api.example.com/v1", several, "",
			[]string{"https://api.example.com/orders.json", "Orders", "https://api.example.com/billing.json"}},
		{"A web page", "https://api.example.com", map[string]string{"/": "<!DOCTYPE html><p>Docs</p>"}, "", []string{"https://api.example.com"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, found := test.site[r.URL.Path]
				if !found {
					w.WriteHeader(http.StatusNotFound)
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			original := http.DefaultTransport
			defer func() { http.DefaultTransport = original }()
			http.DefaultTransport = server.Client().Transport // which reaches the server as any host of example.com
			compiled, err := compile(t.Context(), []string{test.target}, "", false, "")
			if test.tool == "" {
				if err == nil {
					t.Fatal("compiled a target that names no one document")
				}
				for _, choice := range test.says {
					if !strings.Contains(err.Error(), choice) {
						t.Errorf("the refusal does not name %q: %v", choice, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tool, err := compiled.Document.Tool(test.tool); err != nil || tool == nil {
				t.Fatalf("did not compile %s: %v", test.tool, err)
			}
		})
	}
}

// TestCompileFile compiles a description whose document references files next to it, one of which references it back.
func TestCompileFile(t *testing.T) {
	directory := t.TempDir()
	for name, text := range map[string]string{
		"openapi.json": `{"openapi": "3.1.1", "info": {"title": "T", "version": "1"}, "servers": [{"url": "https://api.test"}],
			"paths": {"/pets": {"get": {"operationId": "listPets", "responses": {"200": {"$ref": "responses.yaml#/Pets"}}}}},
			"components": {"schemas": {"Pet": {"$ref": "pet.yaml"}}}}`,
		"responses.yaml": "Pets: {description: ok, content: {application/json: {schema: {type: array, items: {$ref: 'openapi.json#/components/schemas/Pet'}}}}}",
		"pet.yaml":       "{type: object, properties: {name: {type: string, pattern: '^pet'}}}",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(directory)
	compiled, err := compile(t.Context(), []string{"openapi.json"}, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	tool, err := compiled.Document.Tool("listPets")
	if err != nil || tool == nil || !strings.Contains(string(tool.OutputSchema.(json.RawMessage)), "^pet") {
		t.Fatalf("listPets: %+v, %v", tool, err)
	}
}

func TestCompileGraphQL(t *testing.T) {
	directory := t.TempDir()
	schema, operations := filepath.Join(directory, "schema.graphql"), filepath.Join(directory, "viewer.graphql")
	for path, text := range map[string]string{schema: "type Query { viewer: String }", operations: "query Viewer { viewer }"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, arguments := range map[string]struct {
		args   []string
		bearer bool
		header string
	}{
		"a GraphQL flag without operations": {args: []string{"https://api.test/graphql"}, bearer: true},
		"both credentials":                  {args: []string{"https://api.test/graphql", operations}, bearer: true, header: "X-Api-Key"},
	} {
		if _, err := compile(t.Context(), arguments.args, "", arguments.bearer, arguments.header); !errors.Is(err, errUsage) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	compiled, err := compile(t.Context(), []string{"https://api.test/graphql", operations}, schema, false, "X-Api-Key")
	if err != nil {
		t.Fatal(err)
	}
	document := compiled.Document
	if tool, err := document.Tool("Viewer"); err != nil || tool == nil || document.Server != "https://api.test/graphql" ||
		!reflect.DeepEqual(document.Inputs, []om.Input{{Name: "OM_X_API_KEY"}}) {
		t.Fatalf("a GraphQL API with a schema file: %+v, %v", document, err)
	}
}

// TestUpstreamConnections keeps [persistent connections] to an HTTP/1.1 API open across concurrent calls.
//
// [persistent connections]: https://www.rfc-editor.org/rfc/rfc9112.html#section-9.3
func TestUpstreamConnections(t *testing.T) {
	var opened atomic.Int64
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	api.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	api.StartTLS()
	defer api.Close()
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	http.DefaultTransport = api.Client().Transport
	served := document(t, "")
	served.Server = api.URL
	session := connect(t, served, new(false))
	const callers, calls = 32, 20
	var group sync.WaitGroup
	for range callers {
		group.Go(func() {
			for range calls {
				if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "a"}); err != nil || result.IsError {
					t.Errorf("call: %+v, %v", result, err)
					return
				}
			}
		})
	}
	group.Wait()
	if n := opened.Load(); n > 2*callers {
		t.Fatalf("opened %d connections to the API for %d calls from %d callers", n, callers*calls, callers)
	}
}

// TestLegacyClientsStreamEvents streams an API's events to a 2025 client, whose events/stream om receives with the
// event's name in Mcp-Name.
func TestLegacyClientsStreamEvents(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "id: 1\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(api.Close)
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	http.DefaultTransport = api.Client().Transport
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(`{"openapi": "3.1.1", "info": {"title": "T", "version": "1"},
		"servers": [{"url": "https://api.example.test"}], "paths": {"/ticks": {"get": {"operationId": "ticks", "responses": {"200": {"description": "Ticks", "content": {"text/event-stream": {}}}}}}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	compiled.Document.Server = api.URL
	endpoint, err := handler(compiled.Document, new(false))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(endpoint)
	t.Cleanup(server.Close)
	post := func(body string) *http.Response {
		r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(body))
		r.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}, "Mcp-Protocol-Version": {"2025-11-25"}}
		response, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response
	}
	post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`)
	stream := post(`{"jsonrpc":"2.0","id":2,"method":"events/stream","params":{"name":"ticks","arguments":{},"cursor":null}}`)
	if line, err := bufio.NewReader(stream.Body).ReadString('\n'); !strings.Contains(line, `"method":"notifications/events/`) {
		t.Fatalf("first frame = %q, %v", line, err)
	}
}

// TestSearch serves search, describe and call in place of the tools of a document whose tools do not fit on one page of
// tools/list, and as -search says for any document.
func TestSearch(t *testing.T) {
	large, small := document(t, strings.Repeat("w", 256<<10)), document(t, "")
	for _, test := range []struct {
		name     string
		document om.Document
		search   *bool
		tools    []string
	}{
		{"Tools that do not fit on one page", large, nil, []string{"call", "describe", "search"}},
		{"Tools that fit on one page", small, nil, []string{"a", "b"}},
		{"-search", small, new(true), []string{"call", "describe", "search"}},
		{"-search=false", large, new(false), []string{"a", "b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var tools []string
			for tool, err := range connect(t, test.document, test.search).Tools(t.Context(), nil) {
				if err != nil {
					t.Fatal(err)
				}
				tools = append(tools, tool.Name)
			}
			if !reflect.DeepEqual(tools, test.tools) {
				t.Fatalf("listed %v, want %v", tools, test.tools)
			}
		})
	}
}

func document(t *testing.T, description string) om.Document {
	t.Helper()
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: fmt.Appendf(nil, `{"openapi": "3.1.1", "info": {"title": "T", "version": "1"},
		"servers": [{"url": "https://api.example.test"}], "paths": {"/a": {"get": {"operationId": "a", "description": %q}}, "/b": {"get": {"operationId": "b"}}}}`, description)})
	if err != nil {
		t.Fatal(err)
	}
	return compiled.Document
}

func connect(t *testing.T, document om.Document, search *bool) *mcp.ClientSession {
	t.Helper()
	endpoint, err := handler(document, search)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(endpoint)
	t.Cleanup(server.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: server.URL, HTTPClient: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}
