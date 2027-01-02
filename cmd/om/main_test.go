package main

import (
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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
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
			map[string]string{"/spec": `{"x-first": "` + strings.Repeat("w", 64<<10) + `", ` + strings.TrimPrefix(document("own"), "{")}, "own", nil},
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
			compiled, err := compile(t.Context(), []string{test.target}, "", "", false, "")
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
		"responses.yaml": "Pets: {description: ok, content: {application/json: {schema: {type: array, items: {$ref: 'openapi.json#/components/schemas/Pet'}}}, application/xml: null}}",
		"pet.yaml":       "{type: object, properties: {name: {type: string, pattern: '^pet'}}}",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(directory)
	compiled, err := compile(t.Context(), []string{"openapi.json"}, "", "", false, "")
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
		if _, err := compile(t.Context(), arguments.args, "", "", arguments.bearer, arguments.header); !errors.Is(err, errUsage) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	compiled, err := compile(t.Context(), []string{"https://api.test/graphql", operations}, schema, "", false, "X-Api-Key")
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

func TestCompileGRPC(t *testing.T) {
	text, message := descriptorpb.FieldDescriptorProto_TYPE_STRING, ".greeter.v1.Greeting"
	descriptors, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{
		Name: new("greeter.proto"), Package: new("greeter.v1"), Syntax: new("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{Name: new("Greeting"), Field: []*descriptorpb.FieldDescriptorProto{{Name: new("name"), Number: new(int32(1)), Type: &text}}}},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: new("Greeter"), Method: []*descriptorpb.MethodDescriptorProto{
			{Name: new("Greet"), InputType: &message, OutputType: &message},
		}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "api.binpb")
	if err := os.WriteFile(path, descriptors, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{}, {"https://greeter.test", "more"}} {
		if _, err := compile(t.Context(), args, "", path, false, ""); !errors.Is(err, errUsage) {
			t.Errorf("-descriptors with arguments %q: %v, want usage", args, err)
		}
	}
	compiled, err := compile(t.Context(), []string{"https://greeter.test"}, "", path, true, "")
	if err != nil {
		t.Fatal(err)
	}
	page, err := compiled.Document.Tools("")
	if err != nil || len(page.Tools) != 1 || page.Tools[0].Name != "Greeter_Greet" || len(compiled.Document.Inputs) != 1 || compiled.Document.Inputs[0].Name != "OM_TOKEN" {
		t.Fatalf("compiled %+v with inputs %+v: %v", page, compiled.Document.Inputs, err)
	}
}
