package om_test

import (
	"bytes"
	"cmp"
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
	const graphQLShaped = `{"graphql":%d,"title":"T","version":"","server":"https://t.test","inputs":[],"operations":[{"name":"a","inputSchema":{"type":"object"},%s}]}`
	for _, unserved := range []string{fmt.Sprintf(shaped, 2, oauth2), fmt.Sprintf(graphQLShaped, 2, `"kind":"subscription"`), `{"om":2,"operations":[{"name":"a"}]}`} {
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
	for _, unsendable := range []string{
		fmt.Sprintf(shaped, 1, oauth2), fmt.Sprintf(shaped, 1, inBody), fmt.Sprintf(shaped, 1, `"path":"@evil.test/x"`),
		fmt.Sprintf(graphQLShaped, 1, `"kind":"subscription","document":"subscription S { s }"`),
		fmt.Sprintf(graphQLShaped, 1, `"kind":"query"`),
		fmt.Sprintf(graphQLShaped, 1, `"document":"query Q { q }"`),
		`{"openapi":1,"graphql":1,"operations":[]}`,
	} {
		if err := json.Unmarshal([]byte(unsendable), &om.Document{}); err == nil {
			t.Fatalf("decoded a model this version cannot serve: %s", unsendable)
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

// TestGraphQLModel serves a stored GraphQL model, written by hand as its JSON, to show that serving needs no GraphQL
// parser and that the agent sees complete data, partial data with errors, and failures as it should.
func TestGraphQLModel(t *testing.T) {
	const htmlJSON = `{"data":{"viewer":{"login":"octocat"}}}`
	answers := map[string]struct {
		status      int
		contentType string
		body        string
	}{
		"octocat": {200, "application/graphql-response+json", `{"data":{"viewer":{"login":"octocat"}},"extensions":{"cost":{"requested":1}}}`},
		"partial": {294, "application/graphql-response+json", `{"data":{"rename":null},"errors":[{"message":"Forbidden","path":["rename"],"locations":[{"line":1,"column":20}],"extensions":{"code":"FORBIDDEN"}}]}`},
		"invalid": {400, "application/graphql-response+json", `{"errors":[{"message":"Variable \"$login\" got invalid value 5","extensions":{"code":"BAD_USER_INPUT"}}]}`},
		"nonnull": {200, "application/json", `{"data":null,"errors":[{"message":"Not found","path":["viewer",0,"login"]}]}`},
		"unnamed": {200, "application/json", `{"errors":[{"error":"Invalid input","code":30001}]}`},
		"nullish": {502, "application/json", `{"data":{"viewer":{"login":"nullish"}},"errors":[{"message":"Slow","extensions":null}],"extensions":null}`},
		"emptyext": {200, "application/json", `{"data":{"viewer":null},"errors":[{"message":"Slow","extensions":{}}],"extensions":{}}`},
		"badtype": {200, "application/graphql-response+json", `{"data":{"viewer":{"login":42}}}`},
		"proxied": {502, "application/graphql-response+json", `{"data":{"viewer":{"login":"stale"}}}`},
		"gateway": {502, "text/plain", `Bad gateway`},
		"html":    {200, "text/html", htmlJSON},
		"empty":   {503, "", ``},
	}
	type exchange struct {
		request *http.Request
		body    map[string]json.RawMessage
	}
	exchanges := make(chan exchange, len(answers))
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		var variables struct{ Login, Name string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		json.Unmarshal(body["variables"], &variables)
		exchanges <- exchange{r, body}
		answer := answers[cmp.Or(variables.Login, variables.Name)]
		w.Header().Set("Content-Type", answer.contentType)
		w.WriteHeader(answer.status)
		fmt.Fprint(w, answer.body)
	}))
	defer upstream.Close()
	const errors = `"errors":{"type":"array","minItems":1,"items":{"type":"object","properties":{"message":{"type":"string"},"path":{"type":"array"},"extensions":{"type":"object"}},"required":["message"],"additionalProperties":false}},"extensions":{"type":"object"}`
	model := `{"graphql":1,"title":"Example","version":"","server":"` + upstream.URL + `/graphql","inputs":[{"name":"OM_TOKEN"}],
	"operations":[{"name":"Rename","kind":"mutation",
	  "document":"mutation Rename($name: String!) { rename(name: $name) }",
	  "inputSchema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false},
	  "outputSchema":{"type":"object","properties":{"data":{"type":"object"},` + errors + `},"required":["data"],"additionalProperties":false},
	  "security":[{"kind":"bearer","input":"OM_TOKEN"}]},
	 {"name":"Viewer","description":"The signed-in user.","kind":"query",
	  "document":"query Viewer($login: String) { viewer { login } }",
	  "inputSchema":{"type":"object","properties":{"login":{"type":["string","null"]}},"additionalProperties":false},
	  "outputSchema":{"type":"object","properties":{
	    "data":{"type":"object","properties":{"viewer":{"anyOf":[{"type":"object","properties":{"login":{"type":"string"}},"required":["login"],"additionalProperties":false},{"type":"null"}]}},"required":["viewer"],"additionalProperties":false},
	    ` + errors + `},"required":["data"],"additionalProperties":false},
	  "security":[{"kind":"bearer","input":"OM_TOKEN"}]}]}`
	var document om.Document
	if err := json.Unmarshal([]byte(model), &document); err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var again om.Document
	if err := json.Unmarshal(stored, &again); err != nil {
		t.Fatal(err)
	}
	if restored, err := json.Marshal(again); err != nil || !bytes.Equal(restored, stored) || !bytes.HasPrefix(stored, []byte(`{"graphql":1,"title":"Example",`)) {
		t.Fatalf("a GraphQL model did not round-trip as GraphQL format 1: %s: %v", stored, err)
	}
	session, _ := connect(t, again, func(_ context.Context, name string) (string, bool) { return "test-token", name == "OM_TOKEN" }, upstream.Client().Transport)
	page, err := session.ListTools(t.Context(), nil)
	if err != nil || len(page.Tools) != 2 || page.Tools[0].Name != "Rename" || page.Tools[1].Name != "Viewer" {
		t.Fatalf("tools/list: %+v, %v", page, err)
	}
	if rename, viewer := page.Tools[0].Annotations, page.Tools[1].Annotations; rename != nil || viewer == nil || !viewer.ReadOnlyHint {
		t.Fatalf("a mutation has annotations, or a query is not read-only: %+v, %+v", rename, viewer)
	}
	call := func(login string) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "Viewer", Arguments: map[string]any{"login": login}})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	structured := func(result *mcp.CallToolResult) string {
		t.Helper()
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	result := call("octocat")
	sent := <-exchanges
	if request, body := sent.request, sent.body; request.Method != http.MethodPost || request.URL.Path != "/graphql" || request.Header.Get("Content-Type") != "application/json" ||
		request.Header.Get("Accept") != "application/graphql-response+json, application/json;q=0.9" ||
		request.Header.Get("Authorization") != "Bearer test-token" {
		t.Fatalf("GraphQL over HTTP request: %s %s %v", request.Method, request.URL, request.Header)
	} else if len(body) != 3 || string(body["query"]) != `"query Viewer($login: String) { viewer { login } }"` ||
		string(body["operationName"]) != `"Viewer"` || string(body["variables"]) != `{"login":"octocat"}` {
		t.Fatalf("GraphQL request body, which carries exactly query, operationName and variables: %s", body)
	}
	if result.IsError || structured(result) != `{"data":{"viewer":{"login":"octocat"}},"extensions":{"cost":{"requested":1}}}` {
		t.Fatalf("complete result: %+v", result)
	}
	result, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "Rename", Arguments: map[string]any{"name": "partial"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || structured(result) != `{"data":{"rename":null},"errors":[{"extensions":{"code":"FORBIDDEN"},"message":"Forbidden","path":["rename"]}]}` {
		t.Fatalf("partial result: %+v", result)
	}
	if body := (<-exchanges).body; len(body) != 3 || string(body["query"]) != `"mutation Rename($name: String!) { rename(name: $name) }"` ||
		string(body["operationName"]) != `"Rename"` || string(body["variables"]) != `{"name":"partial"}` {
		t.Fatalf("GraphQL mutation request body: %s", body)
	}
	if result := call("nullish"); result.IsError || structured(result) != `{"data":{"viewer":{"login":"nullish"}},"errors":[{"message":"Slow"}]}` {
		t.Fatalf("a result whose extensions are null: %+v", result)
	}
	for login, want := range map[string]string{
		"invalid": "The GraphQL API answered HTTP 400:\n- Variable \"$login\" got invalid value 5 (BAD_USER_INPUT)",
		"nonnull": "The GraphQL API answered HTTP 200:\n- Not found at viewer.0.login",
		"unnamed": "The GraphQL API answered HTTP 200:\n- {\"error\":\"Invalid input\",\"code\":30001}",
		"proxied": `HTTP 502: {"data":{"viewer":{"login":"stale"}}}`,
		"gateway": "HTTP 502: Bad gateway",
		"html":    "HTTP 200: " + htmlJSON,
		"empty":   "HTTP 503",
	} {
		if result := call(login); !result.IsError || result.Content[0].(*mcp.TextContent).Text != want {
			t.Fatalf("%s: %+v", login, result.Content[0])
		}
	}
	if result := call("badtype"); !result.IsError || result.StructuredContent != nil ||
		!strings.HasPrefix(result.Content[0].(*mcp.TextContent).Text, "The upstream response does not match the tool's output schema:") {
		t.Fatalf("a result that violates the output schema: %+v", result)
	}

	requiredExtensions := strings.NewReplacer(`"required":["data"]`, `"required":["data","extensions"]`, `"required":["message"]`, `"required":["message","extensions"]`).Replace(model)
	if err := json.Unmarshal([]byte(requiredExtensions), &document); err != nil {
		t.Fatal(err)
	}
	requiredSession, _ := connect(t, document, func(context.Context, string) (string, bool) { return "test-token", true }, upstream.Client().Transport)
	withExtensions, err := requiredSession.CallTool(t.Context(), &mcp.CallToolParams{Name: "Viewer", Arguments: map[string]any{"login": "emptyext"}})
	if err != nil {
		t.Fatal(err)
	}
	if withExtensions.IsError || structured(withExtensions) != `{"data":{"viewer":null},"errors":[{"extensions":{},"message":"Slow"}],"extensions":{}}` {
		t.Fatalf("a result with required empty extensions: %+v", withExtensions.Content[0])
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
