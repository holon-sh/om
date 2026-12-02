package om_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		switch {
		case strings.HasSuffix(r.URL.Path, "/redirect"):
			http.Redirect(w, r, "/v1/widgets/elsewhere", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/huge"):
			fmt.Fprint(w, "1e9000000")
		default:
			fmt.Fprint(w, `"widget"`)
		}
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
`), []byte("  - url: '{server}/{version}'\n    variables:\n      server: {default: 'http://localhost'}\n      version: {default: v1}\n"), 1)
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
	if again, err := json.Marshal(document); err != nil || !bytes.Equal(again, model) || !bytes.HasPrefix(model, []byte(`{"openapi":1,`)) {
		t.Fatalf("an OpenAPI model did not round-trip as OpenAPI format 1: %v", err)
	}
	inputs := map[string]string{"OM_WIDGET_KEY": "test-key", "OM_SERVER": upstream.URL}
	lookup := func(_ context.Context, name string) (string, bool) { value, set := inputs[name]; return value, set }
	const shaped = `{"openapi":%d,"title":"T","version":"1","server":"https://t.test","inputs":[],"operations":[{"name":"a","method":"GET","inputSchema":{"type":"object"},%s}]}`
	oauth2, inBody := `"path":"/","security":[{"kind":"oauth2"}]`, `"path":"/","parameters":[{"name":"id","in":"body"}]`
	const graphQLShaped = `{"graphql":%d,"title":"T","version":"","server":"https://t.test","inputs":[],"operations":[{"name":"a","inputSchema":{"type":"object"},%s}]}`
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
	for _, served := range []string{
		fmt.Sprintf(shaped, 1, `"path":"/"`),
		fmt.Sprintf(graphQLShaped, 1, `"document":"\nquery\ta { a }","outputSchema":{"type":"object"}`),
	} {
		var stored om.Document
		if err := json.Unmarshal([]byte(served), &stored); err != nil {
			t.Fatalf("an operation this version serves failed to decode: %v", err)
		}
		if tool, err := stored.Tool("a"); err != nil || tool == nil || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("stored tool failed to load as a read-only query: %+v, %v", tool, err)
		}
	}
	for _, unsendable := range []string{
		fmt.Sprintf(shaped, 1, oauth2), fmt.Sprintf(shaped, 1, inBody), fmt.Sprintf(shaped, 1, `"path":"@evil.test/x"`),
		fmt.Sprintf(shaped, 1, `"path":"/","parameters":[{"name":"id"}]`),
		fmt.Sprintf(shaped, 1, `"path":"/","parameters":[{"name":"body","in":"application/x-www-form-urlencoded","fields":{"id":{"in":"path"}}}]`),
		fmt.Sprintf(graphQLShaped, 1, `"document":"subscription S { s }"`),
		fmt.Sprintf(graphQLShaped, 1, `"document":""`),
		`{"openapi":1,"graphql":1,"operations":[]}`,
	} {
		if err := json.Unmarshal([]byte(unsendable), &om.Document{}); err == nil {
			t.Fatalf("decoded a model this version cannot serve: %s", unsendable)
		}
	}
	named := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(named, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for keyword, served := range map[string]bool{"$comment": true, "$schema": false, "$dynamicRef": false} {
		var stored om.Document
		err := json.Unmarshal(fmt.Appendf(nil, shaped, 1, `"path":"/","outputSchema":{"`+keyword+`":"file://`+named+`"}`), &stored)
		if err == nil {
			_, err = stored.Handler(lookup, upstream.Client().Transport)
		}
		if (err == nil) != served {
			t.Fatalf("a model whose %s names a file was served: %t, %v", keyword, err == nil, err)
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
	if page.CacheScope != "public" || page.TTLMs != 60_000 {
		t.Fatalf("a page of tools/list may be kept for %d ms with cacheScope %q, want a minute by anyone", page.TTLMs, page.CacheScope)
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
	if len(tools) != 3 || tools[0].Name != "_constructor" || tools[1].Name != "create-widget" || tools[2].Name != "update-widget" || !tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tools/list: %+v", tools)
	}
	schema, err := json.Marshal(tools[0].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(schema, []byte(`"description":"Widget identifier"`)) {
		t.Fatalf("parameter description did not reach the MCP schema: %s", schema)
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
	if result := callWidget("a/b", json.Number("2e6")); result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != `"widget"` {
		t.Fatalf("tools/call: %+v", result)
	}
	select {
	case request := <-upstreamCalls:
		if request.Method != "GET" || request.URL.EscapedPath() != "/v1/widgets/a%2Fb" ||
			request.URL.Query().Get("filter[min]") != "2000000" || request.Header.Get("X-Widget-Key") != "test-key" ||
			!strings.HasPrefix(request.UserAgent(), "om") {
			t.Fatalf("incorrect upstream request: %s %s from %s", request.Method, request.URL, request.UserAgent())
		}
	default:
		t.Fatal("successful tool call made no upstream request")
	}
	if result := callWidget("A1", 2); !result.IsError || len(upstreamCalls) != 0 {
		t.Fatalf("pattern violation reached the upstream: %+v", result)
	}
	if result := call("update-widget", map[string]any{"id": "a", "user-agent": "widgets/1", "body": map[string]string{"name": "next"}}); result.IsError {
		t.Fatalf("JSON body rejected: %+v", result)
	}
	select {
	case request := <-upstreamCalls:
		body, err := io.ReadAll(request.Body)
		if err != nil || request.Method != "POST" || string(body) != `{"name":"next"}` ||
			request.Header.Get("Content-Type") != "application/json" || request.UserAgent() != "widgets/1" {
			t.Fatalf("incorrect upstream JSON request: %s %s from %s: %v", request.Method, body, request.UserAgent(), err)
		}
	default:
		t.Fatal("successful update made no upstream request")
	}
	for body, want := range map[string]string{
		`{"name": "a b&c=+\u00e9", "id": 9007199254740993, "price": 1.0, "none": null}`:             "id=9007199254740993&name=a+b%26c%3D%2B%C3%A9&price=1",
		`{"tags": ["a", "b", {"n": 9007199254740993}], "address": {"city": "X"}, "grid": [[1, 2]]}`: "address=%7B%22city%22%3A%22X%22%7D&grid=%5B1%2C2%5D&tags=a&tags=b&tags=%7B%22n%22%3A9007199254740993%7D",
		`{"limits": {"min": 1, "max": 2}, "colors": ["red", "blue"], "notes": "x"}`:                 "colors=red,blue&max=2&min=1&notes=%22x%22",
		`{"items": [{"price": "p 1", "data": {"tax": {"on": false}}}, {"codes": ["a", "b"]}, 1]}`:   "items%5B0%5D%5Bdata%5D%5Btax%5D%5Bon%5D=false&items%5B0%5D%5Bprice%5D=p+1&items%5B1%5D%5Bcodes%5D%5B0%5D=a&items%5B1%5D%5Bcodes%5D%5B1%5D=b&items%5B2%5D=1",
		`{"items": ""}`: "items=",
	} {
		if result := call("create-widget", map[string]any{"body": json.RawMessage(body)}); result.IsError {
			t.Fatalf("form body %s rejected: %+v", body, result.Content[0])
		}
		request := <-upstreamCalls
		if sent, err := io.ReadAll(request.Body); err != nil || string(sent) != want || request.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Fatalf("form body %s went out as %s %q, want %q: %v", body, request.Header.Get("Content-Type"), sent, want, err)
		}
	}
	for _, body := range []string{`{"items": {"a][b": 1}}`, `{"label": {"a": 1}}`} {
		if result := call("create-widget", map[string]any{"body": json.RawMessage(body)}); !result.IsError || len(upstreamCalls) != 0 {
			t.Fatalf("a form body with no defined serialization reached the upstream: %s", body)
		}
	}
	for i, id := range []string{"redirect", "huge"} {
		if result := callWidget(id, 1); !result.IsError || len(upstreamCalls) != i+1 {
			t.Fatalf("upstream %s response was followed or accepted: %+v", id, result)
		}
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

	delete(inputs, "OM_SERVER")
	if result := call("update-widget", map[string]any{"id": "a", "body": map[string]string{"name": "next"}}); !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "OM_SERVER") {
		t.Fatalf("a call to a server variable's HTTP default: %+v", result.Content[0])
	}
}

// TestGraphQL compiles a GraphQL API as om serve does, from the schema the endpoint answers introspection with and a
// set of operations files, stores and decodes the model, serves it, and calls its tools. Every successful result
// passes through core's check against the output schema om compiled, so a change to the result schema or to the
// structured result that breaks the other fails here.
func TestGraphQL(t *testing.T) {
	introspected, err := os.ReadFile("internal/graphql/testdata/schema.graphql-js.json")
	if err != nil {
		t.Fatal(err)
	}
	answers := map[string]struct {
		status      int
		contentType string
		body        string
	}{
		"IntrospectionFields": {200, "application/graphql-response+json", `{"data":{}}`},
		"IntrospectionQuery":  {200, "application/json", string(introspected)},
		"Actors":              {200, "application/graphql-response+json", `{"data":{"actors":[{"__typename":"User","name":"Ada"},{"__typename":"Bot","id":"b1"}]},"extensions":{"cost":{"requested":1}}}`},
		"partial":             {294, "application/graphql-response+json", `{"data":{"rename":null},"errors":[{"message":"Forbidden","path":["rename"],"locations":[{"line":1,"column":20}],"extensions":{"code":"FORBIDDEN"}}],"extensions":null}`},
		"unnamed":             {200, "application/json", `{"data":{"rename":null},"errors":[{"code":30001}]}`},
		"invalid":             {400, "application/graphql-response+json", `{"errors":[{"message":"Variable \"$name\" got invalid value 5","extensions":{"code":"BAD_USER_INPUT"}}]}`},
		"nonnull":             {200, "application/json", `{"data":null,"errors":[{"message":"Not found","path":["rename",0,"id"]}]}`},
		"proxied":             {502, "application/graphql-response+json", `{"data":{"rename":{"id":"1","name":"stale"}}}`},
		"legacy":              {502, "application/json", `{"data":{"rename":{"id":"1","name":"legacy"}},"errors":[{"message":"Slow","extensions":null}]}`},
		"emptyext":            {200, "application/json", `{"data":{"rename":null},"errors":[{"message":"Slow","extensions":{}}],"extensions":{}}`},
		"badtype":             {200, "application/graphql-response+json", `{"data":{"rename":{"id":1,"name":"badtype"}}}`},
		"html":                {200, "text/html", `{"data":{"rename":{"id":"1","name":"html"}}}`},
		"empty":               {503, "", ``},
	}
	type exchange struct {
		request *http.Request
		body    map[string]json.RawMessage
	}
	exchanges := make(chan exchange, 16)
	const token = "test-token"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]json.RawMessage
		var request struct {
			OperationName string
			Variables     struct{ Name string }
		}
		raw, err := io.ReadAll(r.Body)
		if err == nil {
			err = errors.Join(json.Unmarshal(raw, &body), json.Unmarshal(raw, &request))
		}
		exchanges <- exchange{r, body}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply, known := answers[request.OperationName]
		if !known {
			reply = answers[request.Variables.Name]
		}
		w.Header().Set("Content-Type", reply.contentType)
		w.WriteHeader(reply.status)
		fmt.Fprint(w, reply.body)
	}))
	defer upstream.Close()
	lookup := func(_ context.Context, name string) (string, bool) { return token, name == "OM_TOKEN" }
	endpoint := upstream.URL + "/graphql"

	schema, err := om.Introspect(t.Context(), endpoint, om.BearerToken{}, lookup, upstream.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	for range len(exchanges) {
		<-exchanges
	}
	long := strings.Repeat("A", 129)
	compiled, err := om.Compile(t.Context(), om.GraphQL{
		Endpoint: endpoint,
		Schema:   schema,
		Operations: map[string][]byte{
			"actors.graphql": []byte(`
"Everyone who matches the filter."
query Actors($filter: Filter!) { actors(filter: $filter) { __typename ... on User { name } ... on Bot { id } } }
query ` + long + ` { raw }
`),
			"change.graphql": []byte(`
mutation Rename($id: ID!, $name: String!) { rename(id: $id, name: $name) { id name } }
subscription Changes { node(id: "1") { id } }
`),
			"duplicate.graphql": []byte(`query Actors { raw }`),
		},
		Credential: om.BearerToken{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var omitted []string
	for _, omission := range compiled.Omitted {
		omitted = append(omitted, omission.Operation)
	}
	if want := []string{"subscription Changes", "query " + long, "query Actors"}; !reflect.DeepEqual(omitted, want) {
		t.Fatalf("omitted %q, want %q", omitted, want)
	}
	stored, err := json.Marshal(compiled.Document)
	if err != nil {
		t.Fatal(err)
	}
	var document om.Document
	if err := json.Unmarshal(stored, &document); err != nil {
		t.Fatal(err)
	}
	if document.Title != strings.TrimPrefix(upstream.URL, "https://") || document.Version != "" || !reflect.DeepEqual(document.Inputs, []om.Input{{Name: "OM_TOKEN"}}) {
		t.Fatalf("stored model: %q %q %+v", document.Title, document.Version, document.Inputs)
	}

	session, _ := connect(t, document, lookup, upstream.Client().Transport)
	page, err := session.ListTools(t.Context(), nil)
	if err != nil || len(page.Tools) != 2 {
		t.Fatalf("tools/list: %+v, %v", page, err)
	}
	actors, rename := page.Tools[0], page.Tools[1]
	input, err := json.Marshal(actors.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if actors.Name != "Actors" || actors.Annotations == nil || !actors.Annotations.ReadOnlyHint ||
		!strings.HasPrefix(actors.Description, "Everyone who matches the filter.\n\n") ||
		!bytes.Contains(input, []byte(`"required":["filter"]`)) || !bytes.Contains(input, []byte(`"Filter"`)) {
		t.Fatalf("query tool: %+v %s", actors, input)
	}
	if rename.Name != "Rename" || rename.Annotations != nil && rename.Annotations.ReadOnlyHint {
		t.Fatalf("a mutation is listed read-only: %+v", rename)
	}

	call := func(name string, arguments map[string]any) (*mcp.CallToolResult, exchange) {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case sent := <-exchanges:
			return result, sent
		default:
			t.Fatalf("%s sent no request: %+v", name, result.Content)
			return nil, exchange{}
		}
	}
	structured := func(result *mcp.CallToolResult) string {
		t.Helper()
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	result, sent := call("Actors", map[string]any{"filter": map[string]any{"name": "Ada"}})
	if result.IsError || structured(result) != `{"data":{"actors":[{"__typename":"User","name":"Ada"},{"__typename":"Bot","id":"b1"}]},"extensions":{"cost":{"requested":1}}}` {
		t.Fatalf("complete result: %+v", result)
	}
	var query string
	json.Unmarshal(sent.body["query"], &query)
	if request, body := sent.request, sent.body; request.Method != http.MethodPost || request.URL.Path != "/graphql" ||
		request.Header.Get("Accept") != "application/graphql-response+json, application/json;q=0.9" ||
		request.Header.Get("Content-Type") != "application/json" ||
		len(body) != 3 || !strings.HasPrefix(query, "query Actors (") ||
		string(body["operationName"]) != `"Actors"` || string(body["variables"]) != `{"filter":{"name":"Ada"}}` {
		t.Fatalf("GraphQL over HTTP request: %s %s %v %s", request.Method, request.URL, request.Header, body)
	}
	result, sent = call("Rename", map[string]any{"id": json.Number("12345678901234567890"), "name": "partial"})
	if string(sent.body["variables"]) != `{"id":12345678901234567890,"name":"partial"}` {
		t.Fatalf("a mutation did not send its variables verbatim: %s", sent.body)
	}
	if result.IsError || structured(result) != `{"data":{"rename":null},"errors":[{"extensions":{"code":"FORBIDDEN"},"message":"Forbidden","path":["rename"]}]}` {
		t.Fatalf("partial result: %+v", result)
	}
	for name, want := range map[string]string{
		"unnamed":  `{"data":{"rename":null},"errors":[{"message":"{\"code\":30001}"}]}`,
		"legacy":   `{"data":{"rename":{"id":"1","name":"legacy"}},"errors":[{"message":"Slow"}]}`,
		"emptyext": `{"data":{"rename":null},"errors":[{"extensions":{},"message":"Slow"}],"extensions":{}}`,
	} {
		if result, _ := call("Rename", map[string]any{"id": "1", "name": name}); result.IsError || structured(result) != want {
			t.Fatalf("%s result, a success: %+v", name, result)
		}
	}
	for name, want := range map[string]string{
		"invalid": "The GraphQL API answered HTTP 400:\n- Variable \"$name\" got invalid value 5 (BAD_USER_INPUT)",
		"nonnull": "The GraphQL API answered HTTP 200:\n- Not found at rename.0.id",
		"proxied": `HTTP 502: {"data":{"rename":{"id":"1","name":"stale"}}}`,
		"html":    `HTTP 200: {"data":{"rename":{"id":"1","name":"html"}}}`,
		"empty":   "HTTP 503",
	} {
		if result, _ := call("Rename", map[string]any{"id": "1", "name": name}); !result.IsError || result.Content[0].(*mcp.TextContent).Text != want {
			t.Fatalf("%s: %+v", name, result.Content[0])
		}
	}
	if result, _ := call("Rename", map[string]any{"id": "1", "name": "badtype"}); !result.IsError || result.StructuredContent != nil ||
		!strings.HasPrefix(result.Content[0].(*mcp.TextContent).Text, "The upstream response does not match the tool's output schema:") {
		t.Fatalf("a result that violates the output schema reached the agent: %+v", result)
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

// TestLargeOutputSchema serves a tool whose output schema is larger than a page of tools/list only with the definition
// it references, as its input schema is: it is listed without the output schema, and its results are still structured
// and checked against it.
func TestLargeOutputSchema(t *testing.T) {
	const api = `openapi: 3.1.1
info: {title: Archive, version: '1'}
servers: [{url: 'https://archive.example.test'}]
paths:
  /large:
    post:
      operationId: large
      requestBody: {content: {application/json: {schema: {$ref: '#/components/schemas/Large'}}}}
      responses: {'200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Large'}}}}}
  /inline:
    get:
      operationId: inline
      responses: {'200': {description: ok, content: {application/json: {schema: {type: object, description: %[1]s}}}}}
  /small:
    get:
      operationId: small
      responses: {'200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Small'}}}}}
components:
  schemas:
    Large: {type: object, properties: {id: {type: string}}, description: %[1]s}
    Small: {type: object, properties: {id: {type: string}}, description: %[2]s}
`
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: fmt.Appendf(nil, api, strings.Repeat("w", 256<<10), strings.Repeat("w", 255<<10))})
	if err != nil {
		t.Fatal(err)
	}
	answer := `{"id": "a"}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, answer)
	}))
	defer upstream.Close()
	document := compiled.Document
	document.Server = upstream.URL
	session, _ := connect(t, document, func(context.Context, string) (string, bool) { return "", false }, upstream.Client().Transport)
	listed := map[string]bool{}
	for tool, err := range session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		listed[tool.Name] = tool.OutputSchema != nil
	}
	if want := map[string]bool{"inline": false, "large": false, "small": true}; !reflect.DeepEqual(listed, want) {
		t.Fatalf("listed with an output schema: %v, want %v", listed, want)
	}
	if tool, err := document.Tool("large"); err != nil || len(tool.InputSchema.(json.RawMessage)) < 256<<10 {
		t.Fatalf("a tool lost its large input schema: %v", err)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "large"})
	if err != nil || result.IsError || !reflect.DeepEqual(result.StructuredContent, map[string]any{"id": "a"}) {
		t.Fatalf("a result whose schema is not listed lost its structure: %+v, %v", result, err)
	}
	answer = `{"id": 1}`
	if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "large"}); err != nil || !result.IsError {
		t.Fatalf("a result was not checked against a schema that is not listed: %+v, %v", result, err)
	}
}

// timedOut is a transport whose every exchange runs out of time, as a host's response-header timeout ends one.
type timedOut struct{}

func (timedOut) RoundTrip(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded }
