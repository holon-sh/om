package om_test

import (
	"bufio"
	"bytes"
	"cmp"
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
	"slices"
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
		case strings.HasSuffix(r.URL.Path, "/page"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<p>widget</p>")
		case strings.HasPrefix(r.UserAgent(), "binary"):
			w.Header()["Content-Type"] = strings.Fields(r.UserAgent())[1:]
			w.Write([]byte{0x89, 'P', 'N', 'G', 0xff})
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
	fixture = bytes.Replace(fixture, []byte(`'https://{region}.example.test/v2', variables: {region: {default: us, enum: [us, eu]}}`),
		[]byte(`'{server}/v2', variables: {server: {default: 'http://localhost'}}`), 1)
	fixture = bytes.Replace(fixture, []byte("              schema: {minimum: 0}\n"),
		[]byte("              schema: {minimum: 0}\n            'text/html; charset=utf-8': {schema: {type: string}}\n"), 1)
	fixture = bytes.Replace(fixture, []byte("            $ref: '#/components/schemas/Filter'\n"),
		[]byte("            $ref: '#/components/schemas/Filter'\n        - {name: 'rel[owner]', in: query, schema: {type: string}}\n        - {name: '', in: query, schema: {type: string}}\n"), 1)
	fixture = bytes.Replace(fixture, []byte("      operationId: constructor\n"),
		[]byte("      operationId: constructor\n      description: "+strings.Repeat("w", 256<<10)+"\n"), 1)
	compiled := mustCompile(t, om.OpenAPI{Data: fixture})
	document := roundTripDocument(t, compiled.Document, `{"openapi":4,`)
	if servers, err := document.Servers(); err != nil || !slices.Equal(servers, []string{"{OM_SERVER}/{OM_VERSION}", "{OM_SERVER}/v2"}) {
		t.Fatalf("servers: %q, %v", servers, err)
	}
	inputs := map[string]string{"OM_X_WIDGET_KEY": "test-key", "OM_SERVER": upstream.URL}
	lookup := mapLookup(inputs)
	const shaped = `{"openapi":%d,"title":"T","version":"1","server":"https://t.test","inputs":[],"operations":[{"name":"a","method":"GET","inputSchema":{"type":"object"},%s}]}`
	oauth2, inBody := `"path":"/","security":[{"kind":"oauth2"}]`, `"path":"/","parameters":[{"name":"id","in":"body"}]`
	const graphQLShaped = `{"graphql":%d,"title":"T","version":"","server":"https://t.test","inputs":[],"operations":[{"name":"a","inputSchema":{"type":"object"},%s}]}`
	for _, unserved := range []string{fmt.Sprintf(shaped, 1, oauth2), `{"om":2,"operations":[{"name":"a"}]}`} {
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
		fmt.Sprintf(shaped, 2, `"path":"/"`),
		fmt.Sprintf(shaped, 3, `"path":"/"`),
		strings.Replace(fmt.Sprintf(shaped, 3, `"path":"/"`), "GET", "QUERY", 1),
		strings.Replace(fmt.Sprintf(shaped, 3, `"path":"/"`), "GET", "PROPFIND", 1),
		fmt.Sprintf(graphQLShaped, 2, `"document":"\nquery\ta { a }","outputSchema":{"type":"object"}`),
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
		fmt.Sprintf(shaped, 3, oauth2), fmt.Sprintf(shaped, 3, inBody), fmt.Sprintf(shaped, 3, `"path":"@evil.test/x"`),
		strings.Replace(fmt.Sprintf(shaped, 3, `"path":"/"`), "GET", "track", 1),
		strings.Replace(fmt.Sprintf(shaped, 3, `"path":"/"`), "GET", "(COPY)", 1),
		fmt.Sprintf(shaped, 3, `"path":"/","parameters":[{"name":"id"}]`),
		fmt.Sprintf(shaped, 3, `"path":"/","parameters":[{"name":"body","in":"application/x-www-form-urlencoded","fields":{"id":{"in":"path"}}}]`),
		fmt.Sprintf(shaped, 3, `"path":"/"}],"events":[{"name":"e","inputSchema":{"type":"object"},"payloadSchema":{"type":"object"},"path":"@evil.test/x"`),
		fmt.Sprintf(graphQLShaped, 2, `"document":"subscription S { s }"`),
		fmt.Sprintf(graphQLShaped, 2, `"document":""`),
		fmt.Sprintf(graphQLShaped, 2, `"document":"query a { a }"}],"events":[{"name":"e","document":"query e { e }"`),
		`{"openapi":2,"graphql":2,"operations":[]}`,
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
		err := json.Unmarshal(fmt.Appendf(nil, shaped, 3, `"path":"/","outputSchema":{"`+keyword+`":"file://`+named+`"}`), &stored)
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
	if len(tools) != 6 || tools[0].Name != "_constructor" || tools[1].Name != "create-widget" || tools[3].Name != "update-widget" || !tools[0].Annotations.ReadOnlyHint ||
		tools[1].Description != "Create a widget" {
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
		return call("_constructor", map[string]any{"id": id, "filter": map[string]any{"min": min, "category": nil}, "rel_owner_": "me", "_": "you"})
	}
	if result := callWidget("a/b", json.Number("2e6")); result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != `"widget"` {
		t.Fatalf("tools/call: %+v", result)
	}
	select {
	case request := <-upstreamCalls:
		if request.Method != "GET" || request.URL.EscapedPath() != "/v1/widgets/a%2Fb" ||
			request.URL.Query().Get("filter[min]") != "2000000" || request.URL.Query().Get("rel[owner]") != "me" || request.URL.Query().Get("") != "you" || request.Header.Get("X-Widget-Key") != "test-key" ||
			!strings.HasPrefix(request.UserAgent(), "om") {
			t.Fatalf("incorrect upstream request: %s %s from %s", request.Method, request.URL, request.UserAgent())
		}
	default:
		t.Fatal("successful tool call made no upstream request")
	}
	if result := callWidget("page", 1); result.IsError || result.StructuredContent != "<p>widget</p>" {
		t.Fatalf("an HTML answer the description lists: %+v", result)
	}
	<-upstreamCalls
	if result := callWidget("A1", 2); !result.IsError || len(upstreamCalls) != 0 {
		t.Fatalf("pattern violation reached the upstream: %+v", result)
	}
	if result := call("update-widget", map[string]any{"id": "a", "user-agent": "widgets/1", "body": map[string]string{"name": "next"}}); result.IsError {
		t.Fatalf("JSON body rejected: %+v", result)
	}
	select {
	case request := <-upstreamCalls:
		body, err := io.ReadAll(request.Body)
		if err != nil || request.Method != "POST" || request.URL.Path != "/v2/widgets/a" || string(body) != `{"name":"next"}` ||
			request.Header.Get("Content-Type") != "application/json" || request.UserAgent() != "widgets/1" {
			t.Fatalf("incorrect upstream JSON request: %s %s from %s: %v", request.Method, body, request.UserAgent(), err)
		}
	default:
		t.Fatal("successful update made no upstream request")
	}
	if result := call("describe-widget", map[string]any{"id": "a", "body": "**ünd**"}); result.IsError {
		t.Fatalf("text body rejected: %+v", result.Content[0])
	}
	if request := <-upstreamCalls; request.Method != "PUT" || request.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("text body went out as %s %s", request.Method, request.Header.Get("Content-Type"))
	} else if sent, err := io.ReadAll(request.Body); err != nil || string(sent) != "**ünd**" {
		t.Fatalf("text body went out as %q: %v", sent, err)
	}
	if tool, err := document.Tool("upload-image"); err != nil || !strings.Contains(fmt.Sprint(tool.InputSchema), `"body":{"contentEncoding":"base64","contentMediaType":"image/png","type":"string"}`) {
		t.Fatalf("a binary body's schema: %v, %v", tool.InputSchema, err)
	}
	if result := call("upload-image", map[string]any{"body": "iVBOR/8="}); result.IsError {
		t.Fatalf("binary body rejected: %+v", result.Content[0])
	}
	if request := <-upstreamCalls; request.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("binary body went out as %s", request.Header.Get("Content-Type"))
	} else if sent, err := io.ReadAll(request.Body); err != nil || string(sent) != "\x89PNG\xff" {
		t.Fatalf("binary body went out as %q: %v", sent, err)
	}
	if result := call("upload-image", map[string]any{"body": "not base64"}); !result.IsError || len(upstreamCalls) != 0 {
		t.Fatalf("a body argument that is not base64 reached the upstream: %+v", result.Content[0])
	}
	if tool, err := document.Tool("upload-file"); err != nil || !strings.Contains(fmt.Sprint(tool.InputSchema), `"file":{"contentEncoding":"base64","contentMediaType":"application/octet-stream","description":"The file","type":"string"}`) {
		t.Fatalf("a binary part's schema: %v, %v", tool.InputSchema, err)
	}
	if result := call("upload-file", map[string]any{"body": map[string]any{"file": "iVBOR/8=", "purpose": "é x", "expand": []string{"a", "b"}, "meta": map[string]int{"n": 1}}}); result.IsError {
		t.Fatalf("multipart body rejected: %+v", result.Content[0])
	}
	request := <-upstreamCalls
	reader, err := request.MultipartReader()
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for {
		part, err := reader.NextPart()
		if err != nil {
			break
		}
		content, _ := io.ReadAll(part)
		parts = append(parts, fmt.Sprintf("%s %s %q", part.Header.Get("Content-Disposition"), part.Header.Get("Content-Type"), content))
	}
	if want := []string{
		`form-data; name="expand[0]" text/plain; charset=utf-8 "a"`, `form-data; name="expand[1]" text/plain; charset=utf-8 "b"`,
		`form-data; name="file" application/octet-stream "\x89PNG\xff"`, `form-data; name="meta" application/json "{\"n\":1}"`,
		`form-data; name="purpose" text/plain; charset=utf-8 "é x"`,
	}; !strings.HasPrefix(request.Header.Get("Content-Type"), "multipart/form-data; boundary=") || !slices.Equal(parts, want) {
		t.Fatalf("multipart body went out as %s:\n%s", request.Header.Get("Content-Type"), strings.Join(parts, "\n"))
	}
	for mediaType, want := range map[string]string{
		"image/png":       `{"type":"image","mimeType":"image/png","data":"iVBOR/8="}`,
		"application/pdf": `{"type":"resource","resource":{"uri":"URL","mimeType":"application/pdf","blob":"iVBOR/8="}}`,
		"":                `{"type":"resource","resource":{"uri":"URL","mimeType":"application/octet-stream","blob":"iVBOR/8="}}`,
	} {
		result := call("update-widget", map[string]any{"id": "a", "user-agent": "binary " + mediaType, "body": map[string]string{"name": "next"}})
		<-upstreamCalls
		want = strings.Replace(want, "URL", upstream.URL+"/v2/widgets/a", 1)
		if content, err := json.Marshal(result.Content); result.IsError || err != nil || string(content) != "["+want+"]" {
			t.Fatalf("a %q response went out as %s: %v", mediaType, content, err)
		}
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

	var reply struct{ Result struct{ ResultType string } }
	answer(t, wire(t.Context(), endpoint, "tools/call", "update-widget", map[string]any{
		"name": "update-widget", "arguments": map[string]any{"id": "a", "body": map[string]any{"name": "next"}},
	}), &reply)
	if reply.Result.ResultType != "complete" {
		t.Fatalf("a 2026-07-28 tools/call result went out with resultType %q", reply.Result.ResultType)
	}

	late, _ := connect(t, document, lookup, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded }))
	result, err := late.CallTool(t.Context(), &mcp.CallToolParams{Name: "update-widget", Arguments: map[string]any{"id": "a", "body": map[string]string{"name": "next"}}})
	if err != nil || !result.IsError || result.Content[0].(*mcp.TextContent).Text != "The upstream API did not answer in time." {
		t.Fatalf("a call that ran out of time: %+v, %v", result, err)
	}

	delete(inputs, "OM_SERVER")
	if result := call("update-widget", map[string]any{"id": "a", "body": map[string]string{"name": "next"}}); !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "OM_SERVER") {
		t.Fatalf("a call to a server variable's HTTP default: %+v", result.Content[0])
	}
}

func TestEvents(t *testing.T) {
	const tick = `{"type": "object", "required": ["data"], "properties": {"event": {"const": "tick"}, "id": {"type": "string"},
  "data": {"type": "string", "contentMediaType": "application/json", "contentSchema": {"type": "object", "properties": {"n": {"type": "integer"}}}}}}`
	const api = `openapi: 3.2.0
info: {title: Rates, version: '1'}
servers: [{url: 'https://rates.example.test'}]
components:
  parameters:
    resume: {name: Last-Event-ID, in: header, schema: {type: string}}
paths:
  /rate:
    get:
      operationId: rate
      parameters: [{$ref: '#/components/parameters/resume'}]
      responses:
        '200':
          description: The rate, now or as it changes
          content:
            application/json: {schema: {type: object, properties: {rate: {type: number}}}}
            text/event-stream: {}
  /ticks:
    get:
      operationId: ticks
      summary: One event per tick
      parameters: [{name: symbol, in: query, required: true, schema: {type: string}}, {$ref: '#/components/parameters/resume'}]
      responses: {'200': {description: Ticks, content: {text/event-stream: {itemSchema: ` + tick + `}}}}
  /orders:
    post:
      operationId: order
      responses: {'200': {description: The order's fills, content: {text/event-stream: {}}}}
`
	resumed, closed := make(chan string, 16), make(chan struct{}, 16)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		symbol, last := r.URL.Query().Get("symbol"), r.Header.Get("Last-Event-ID")
		resumed <- cmp.Or(last, "none")
		switch symbol {
		case "denied":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "No access")
			return
		case "down":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case symbol == "huge":
			fmt.Fprintf(w, "data: %s\n\n", strings.Repeat("x", 1<<20))
			return
		case symbol == "large":
			fmt.Fprintf(w, "id: 1\ndata: %[1]s\n\nid: 2\ndata: %[1]s\n\n", strings.Repeat("x", 600<<10))
			return
		case symbol == "odd":
			fmt.Fprint(w, "event: other\ndata: {}\n\nid: 7\nevent: tick\ndata: {\"n\":7}\n\n")
			return
		case last == "":
			fmt.Fprint(w, "id: 1\nevent: tick\ndata: {\"n\":1}\n\nid: 2\nevent: tick\ndata: {\"n\":2}\n\n")
		default:
			fmt.Fprint(w, ": keep-alive\n\nevent: ping\n\ndata: {\"n\":3}\n\n")
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		closed <- struct{}{}
	}))
	defer upstream.Close()

	compiled := mustCompile(t, om.OpenAPI{Data: []byte(api)})
	document := roundTripDocument(t, compiled.Document, `{"openapi":2,`)
	document.Server = upstream.URL
	session, endpoint := connect(t, document, mapLookup(nil), upstream.Client().Transport)
	if _, declared := session.InitializeResult().Capabilities.Extensions["io.modelcontextprotocol/events"]; !declared {
		t.Fatal("a server with event types does not declare the Events extension")
	}
	tools := map[string]bool{}
	for tool, err := range session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		input, err := json.Marshal(tool.InputSchema)
		tools[tool.Name] = err == nil && bytes.Contains(input, []byte("Last-Event-ID"))
	}
	if want := map[string]bool{"order": false, "rate": true}; !reflect.DeepEqual(tools, want) {
		t.Fatalf("tools, by whether Last-Event-ID is an argument: %v, want %v", tools, want)
	}

	var list struct {
		Result struct{ Events []map[string]any }
	}
	answer(t, wire(t.Context(), endpoint, "events/list", "", map[string]any{}), &list)
	var want []map[string]any
	if err := json.Unmarshal([]byte(`[
  {"name": "rate", "delivery": ["poll", "push"], "inputSchema": {"type": "object", "properties": {}, "additionalProperties": false},
    "payloadSchema": {"type": "object", "required": ["data"], "properties": {"data": {"type": "string"}, "event": {"type": "string"}, "id": {"type": "string"}}}},
  {"name": "ticks", "description": "One event per tick", "delivery": ["poll", "push"], "payloadSchema": `+tick+`,
    "inputSchema": {"type": "object", "properties": {"symbol": {"type": "string"}}, "required": ["symbol"], "additionalProperties": false}}
]`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list.Result.Events, want) {
		t.Fatalf("events/list: %v", list.Result.Events)
	}

	type frame struct {
		Method string
		Params struct {
			Cursor      *string
			Truncated   bool
			HasMore     bool
			Events      []json.RawMessage
			HeartbeatMs int
			EventID     string
			Name        string
			Data        json.RawMessage
			Error       struct{ Code int }
			Meta        struct {
				SubscriptionID int `json:"io.modelcontextprotocol/subscriptionId"`
			} `json:"_meta"`
		}
		Result *struct{ ResultType string }
	}
	ticks := func(symbol string, cursor any) map[string]any {
		return map[string]any{"name": "ticks", "arguments": map[string]any{"symbol": symbol}, "cursor": cursor}
	}
	subscribe := func(params map[string]any, want int) (frames []frame) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		response, err := http.DefaultClient.Do(wire(ctx, endpoint, "events/stream", "ticks", params))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.Header.Get("Content-Type") != "text/event-stream" {
			body, _ := io.ReadAll(response.Body)
			t.Fatalf("events/stream did not stream: HTTP %d %s", response.StatusCode, body)
		}
		for lines := bufio.NewScanner(response.Body); len(frames) < want && lines.Scan(); {
			if lines.Text() == "" {
				continue
			}
			data, isData := strings.CutPrefix(lines.Text(), "data: ")
			var f frame
			if !isData || json.Unmarshal([]byte(data), &f) != nil || f.Result == nil && f.Params.Meta.SubscriptionID != 7 {
				t.Fatalf("not a frame of subscription 7: %q", lines.Text())
			}
			frames = append(frames, f)
		}
		return frames
	}
	at := func(f frame, id string) bool {
		return f.Params.Cursor != nil && strings.HasSuffix(*f.Params.Cursor, ":"+id)
	}
	event := func(f frame, id, data, cursor string) bool {
		return f.Method == "notifications/events/event" && f.Params.Name == "ticks" && (id == "" || f.Params.EventID == id) &&
			string(f.Params.Data) == data && at(f, cursor)
	}
	outline := func(frames []frame) (names []string) {
		for _, f := range frames {
			name := strings.TrimPrefix(f.Method, "notifications/events/")
			if f.Result != nil {
				name = f.Result.ResultType
			}
			if f.Params.Error.Code != 0 {
				name += fmt.Sprint(" ", f.Params.Error.Code)
			}
			names = append(names, name)
		}
		return names
	}

	first := subscribe(ticks("EURUSD", nil), 3)
	if active := first[0].Params; first[0].Method != "notifications/events/active" || !at(first[0], "") || active.Truncated || active.HeartbeatMs != 30_000 {
		t.Fatalf("a subscription from now was not confirmed at the position of now: %+v", first[0])
	}
	if !event(first[1], "1", `{"data":"{\"n\":1}","event":"tick","id":"1"}`, "1") || !event(first[2], "2", `{"data":"{\"n\":2}","event":"tick","id":"2"}`, "2") {
		t.Fatalf("the API's events: %+v", first[1:])
	}
	if from := <-resumed; from != "none" {
		t.Fatalf("a subscription from now asked the API to resume after %q", from)
	}
	<-closed
	again := subscribe(ticks("EURUSD", *first[2].Params.Cursor), 2)
	if from := <-resumed; from != "2" || *again[0].Params.Cursor != *first[2].Params.Cursor || again[0].Params.Truncated {
		t.Fatalf("a subscription did not resume after its cursor: the API was sent %q, and confirmed %+v", from, again[0].Params)
	}
	if <-closed; !event(again[1], "", `{"data":"{\"n\":3}"}`, "2") || again[1].Params.EventID == "2" {
		t.Fatalf("an event without an id: %+v", again[1])
	}
	stale := ticks("EURUSD", "1000:2")
	stale["maxAgeMs"] = 60_000
	if active := subscribe(stale, 1)[0]; !active.Params.Truncated || !at(active, "") || <-resumed != "none" {
		t.Fatalf("a cursor older than maxAgeMs did not start from now, truncated: %+v", active.Params)
	}
	<-closed
	for symbol, want := range map[string][]string{
		"odd":  {"active", "error -32603", "event", "complete"},
		"huge": {"active", "terminated -32025", "complete"},
	} {
		got := outline(subscribe(ticks(symbol, nil), 10))
		if <-resumed; !slices.Equal(got, want) {
			t.Fatalf("the stream of %s: %v, want %v", symbol, got, want)
		}
	}

	capped := ticks("EURUSD", "1000:")
	capped["maxEvents"] = 1
	for _, test := range []struct {
		name            string
		params          map[string]any
		from, at        string
		events          int
		truncated, more bool
	}{
		{"a poll from now, which returns the API's position and none of its events", ticks("EURUSD", nil), "none", "2", 0, false, false},
		{"a poll from a cursor, past an event without an id", ticks("EURUSD", "1000:2"), "2", "2", 1, false, false},
		{"a poll from a cursor without an id, past maxEvents", capped, "none", "1", 1, true, true},
		{"a poll past 1 MiB of events", ticks("large", "1000:0"), "0", "1", 1, false, true},
		{"a poll past an event the payload schema refuses", ticks("odd", "1000:7"), "7", "7", 1, false, false},
	} {
		var f frame
		answer(t, wire(t.Context(), endpoint, "events/poll", "ticks", test.params), &struct{ Result any }{&f.Params})
		if from := <-resumed; from != test.from || !at(f, test.at) || len(f.Params.Events) != test.events ||
			f.Params.Truncated != test.truncated || f.Params.HasMore != test.more {
			t.Errorf("%s: resumed the API after %q: %+v", test.name, from, f.Params)
		}
	}

	for _, test := range []struct {
		name, method, header string
		params               map[string]any
		status, code         int
		data                 string
	}{
		{"an unknown event type", "events/stream", "missing", map[string]any{"name": "missing"}, 200, -32023, `{"kind":"event"}`},
		{"arguments the input schema refuses", "events/stream", "ticks", map[string]any{"name": "ticks", "arguments": map[string]any{}}, 400, -32602, ""},
		{"a cursor om did not issue", "events/stream", "ticks", ticks("EURUSD", "2"), 400, -32602, ""},
		{"an Mcp-Name that is not the event type's", "events/stream", "rate", ticks("EURUSD", nil), 400, -32020, ""},
		{"a poll of an event too large to return", "events/poll", "ticks", ticks("huge", nil), 200, -32025, `{"limit":"eventSize"}`},
		{"a webhook to remove", "events/unsubscribe", "ticks", map[string]any{"name": "ticks"}, 200, -32023, `{"kind":"subscription"}`},
		{"an API that refuses the principal", "events/stream", "ticks", ticks("denied", nil), 200, -32024, `{"reason":"HTTP 403: No access"}`},
		{"an API that fails", "events/stream", "ticks", ticks("down", nil), 200, -32603, `{"reason":"HTTP 503"}`},
	} {
		var reply struct {
			Error struct {
				Code int
				Data json.RawMessage
			}
		}
		if status := answer(t, wire(t.Context(), endpoint, test.method, test.header, test.params), &reply); status != test.status ||
			reply.Error.Code != test.code || test.data != "" && string(reply.Error.Data) != test.data {
			t.Errorf("%s: HTTP %d, error %d %s", test.name, status, reply.Error.Code, reply.Error.Data)
		}
	}

	graphQL := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		const (
			result    = "event:next\ndata:{\"data\":{\"ticks\":{\"n\":1}}}\n\n"
			undefined = "event: ping\ndata: {}\n\n"
			complete  = "event:complete\ndata:\n\n"
		)
		fmt.Fprint(w, result+undefined+complete)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer graphQL.Close()
	compiled = mustCompile(t, om.GraphQL{
		Endpoint: graphQL.URL,
		Schema:   []byte("type Query { rate: Float } type Tick { n: Int! } type Subscription { ticks(symbol: String!): Tick! }"),
		Operations: map[string][]byte{"ticks.graphql": []byte(`
subscription ticks($symbol: String!) { ... on Subscription { ticks(symbol: $symbol) { n } } }
subscription Aliased { ...Ticks other: ticks(symbol: "B") { n } }
subscription Skipped($no: Boolean!) { ticks(symbol: "A") @skip(if: $no) { n } }
subscription Typename { __typename }
fragment Ticks on Subscription { ticks(symbol: "A") { n } }
`)},
	})
	if omitted, want := omittedOps(compiled), []string{"subscription Aliased", "subscription Skipped", "subscription Typename"}; !slices.Equal(omitted, want) {
		t.Fatalf("subscriptions that do not select exactly one root field, whatever the variables: omitted %v, want %v", omitted, want)
	}
	document = roundTripDocument(t, compiled.Document, `{"graphql":2,`)
	_, endpoint = connect(t, document, mapLookup(nil), graphQL.Client().Transport)
	var listed struct {
		Result struct{ Events []struct{ Delivery []string } }
	}
	if answer(t, wire(t.Context(), endpoint, "events/list", "", map[string]any{}), &listed); !slices.Equal(listed.Result.Events[0].Delivery, []string{"push"}) {
		t.Fatalf("a GraphQL subscription, which cannot resume, is delivered by %v", listed.Result.Events[0].Delivery)
	}
	streamed := subscribe(ticks("EURUSD", "1000:2"), 10)
	if got, want := outline(streamed), []string{"active", "event", "complete"}; !slices.Equal(got, want) ||
		streamed[0].Params.Cursor != nil || string(streamed[1].Params.Data) != `{"data":{"ticks":{"n":1}}}` {
		t.Fatalf("a GraphQL subscription, which cannot resume, under a type condition on its root, ending at complete: %v, want %v: %+v", got, want, streamed)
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
	compiled := mustCompile(t, om.GraphQL{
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
`),
			"duplicate.graphql": []byte(`query Actors { raw }`),
		},
		Credential: om.BearerToken{},
	})
	if omitted, want := omittedOps(compiled), []string{"query " + long, "query Actors"}; !reflect.DeepEqual(omitted, want) {
		t.Fatalf("omitted %q, want %q", omitted, want)
	}
	document := roundTripDocument(t, compiled.Document, `{"graphql":2,`)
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

func mustCompile(t *testing.T, source om.Source) om.Compiled {
	t.Helper()
	compiled, err := om.Compile(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func roundTripDocument(t *testing.T, doc om.Document, prefix string) om.Document {
	t.Helper()
	model, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var decoded om.Document
	if err := json.Unmarshal(model, &decoded); err != nil {
		t.Fatal(err)
	}
	if again, err := json.Marshal(decoded); err != nil || !bytes.Equal(again, model) || !bytes.HasPrefix(model, []byte(prefix)) {
		t.Fatalf("document did not round-trip with prefix %s: %v", prefix, err)
	}
	return decoded
}

func omittedOps(compiled om.Compiled) []string {
	var ops []string
	for _, omission := range compiled.Omitted {
		ops = append(ops, omission.Operation)
	}
	return ops
}

func mapLookup(values map[string]string) func(context.Context, string) (string, bool) {
	return func(_ context.Context, name string) (string, bool) { v, ok := values[name]; return v, ok }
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

func wire(ctx context.Context, endpoint, method, name string, params map[string]any) *http.Request {
	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo": map[string]any{"name": "test", "version": "1"},
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	request.Header = http.Header{
		"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"},
		"Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {method},
	}
	if name != "" {
		request.Header.Set("Mcp-Name", name)
	}
	return request
}

func answer(t *testing.T, request *http.Request, reply any) int {
	t.Helper()
	response, err := http.DefaultClient.Do(request)
	if err == nil {
		defer response.Body.Close()
		err = json.NewDecoder(response.Body).Decode(reply)
	}
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode
}

// TestOpenCollection serves an OpenCollection's HTTP requests: a variable that begins a URL is a server input whose
// default the collection's environment sets, path and query parameters and headers are arguments, a request that
// inherits auth sends its folder's or the collection's, one that names none sends none, multipart file parts match
// their content types, and invalid requests are omitted in source order without blocking valid ones.
func TestOpenCollection(t *testing.T) {
	requests := make(chan *http.Request, 3)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		requests <- r
		fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()
	const collection = `info: {name: Shop, version: '2'}
opencollection: 1.0.0
tags: [shop]
config:
  environments: [{name: Production, variables: [{name: baseUrl, value: 'https://shop.example.test/api'}]}]
request:
  headers: [{name: X-Client, value: om}, {name: Authorization, value: ignored}]
  auth: {type: bearer, token: '{{token}}'}
items:
  - info: {name: LocalHealth, type: http}
    http: {method: GET, url: 'http://localhost:8080/health'}
  - info: {name: Orders, type: folder}
    items:
      - info: {name: getOrder, type: http}
        http:
          method: GET
          url: '{{baseUrl}}/orders/:id?verbose=true'
          params: [{name: id, value: '', type: path, description: Order id}, {name: verbose, value: 'true', type: query}]
          auth: inherit
      - info: {name: createOrder, type: http}
        http: {method: POST, url: '{{baseUrl}}/orders', body: {type: json, data: '{"sku": "a1"}'}}
      - info: {name: findOrders, type: http}
        http: {method: QUERY, url: '{{baseUrl}}/orders', body: {type: json, data: '{"sku": "a1"}'}}
      - info: {name: listOrders, type: http}
        http: {method: get, url: '{{baseUrl}}/orders'}
      - info: {name: getOrderOtherHost, type: http}
        http: {method: GET, url: 'https://alt.example.test/orders/{{id}}'}
  - info: {name: Uploads, type: folder}
    request:
      auth: {type: apikey, key: X-Upload-Key, placement: header}
    items:
      - info: {name: uploadReceipt, type: http}
        http:
          method: POST
          url: '{{baseUrl}}/receipts'
          auth: inherit
          body:
            type: multipart-form
            data:
              - {name: receipt, type: file, contentType: image/png}
              - {name: note, type: file, contentType: text/plain}
  - info: {name: Search, type: graphql}
  - info: {name: Ping, type: http}
    http: {method: GET, url: /ping}
`
	compiled := mustCompile(t, om.OpenAPI{Data: []byte(collection)})
	document := compiled.Document
	if document.Server != "{OM_BASEURL}" || *document.Inputs[0].Default != "https://shop.example.test/api" || !slices.Equal(omittedOps(compiled), []string{"LocalHealth", "listOrders", "Search", "Ping"}) {
		t.Fatalf("server %q, inputs %+v, omitted %v", document.Server, document.Inputs, compiled.Omitted)
	}
	inputs := map[string]string{"OM_BASEURL": upstream.URL + "/api", "OM_TOKEN": "secret", "OM_X_UPLOAD_KEY": "up"}
	session, _ := connect(t, document, mapLookup(inputs), upstream.Client().Transport)
	for name, arguments := range map[string]map[string]any{
		"getOrder":      {"id": "42", "verbose": "true", "X-Client": "om"},
		"createOrder":   {"body": map[string]any{"sku": "b2"}},
		"findOrders":    {"body": map[string]any{"sku": "b2"}},
		"uploadReceipt": {"body": map[string]any{"receipt": "cG5n", "note": "hello"}},
	} {
		if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments}); err != nil || result.IsError {
			t.Fatalf("%s: %+v, %v", name, result, err)
		}
		r := <-requests
		body, _ := io.ReadAll(r.Body)
		if name == "uploadReceipt" {
			if r.Header.Get("X-Upload-Key") != "up" || r.Header.Get("Authorization") != "" ||
				!bytes.Contains(body, []byte("Content-Type: image/png")) || !bytes.Contains(body, []byte("png")) ||
				!bytes.Contains(body, []byte("Content-Type: text/plain; charset=utf-8")) || !bytes.Contains(body, []byte("\r\n\r\nhello\r\n")) {
				t.Fatalf("uploadReceipt sent key=%q auth=%q body=%q", r.Header.Get("X-Upload-Key"), r.Header.Get("Authorization"), body)
			}
			continue
		}
		got := r.Method + " " + r.URL.RequestURI() + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Client") + " " + string(body)
		if want := map[string]string{
			"getOrder":    "GET /api/orders/42?verbose=true Bearer secret om ",
			"createOrder": `POST /api/orders   {"sku":"b2"}`,
			"findOrders":  `QUERY /api/orders   {"sku":"b2"}`,
		}[name]; got != want {
			t.Fatalf("%s sent %q, want %q", name, got, want)
		}
	}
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
    get:
      operationId: changes
      responses: {'200': {description: ok, content: {text/event-stream: {itemSchema: {$ref: '#/components/schemas/Large'}}}}}
  /inline:
    get:
      operationId: inline
      responses: {'200': {description: ok, content: {application/json: {schema: {type: object, description: %[1]s}}}}}
  /small:
    get:
      operationId: small
      responses:
        '200':
          description: ok
          content: {application/json: {schema: {$ref: '#/components/schemas/Small'}}, text/event-stream: {itemSchema: {$ref: '#/components/schemas/Small'}}}
components:
  schemas:
    Large: {type: object, properties: {id: {type: string}}, description: %[1]s}
    Small: {type: object, properties: {id: {type: string}}, description: %[2]s}
`
	compiled := mustCompile(t, om.OpenAPI{Data: fmt.Appendf(nil, api, strings.Repeat("w", 256<<10), strings.Repeat("w", 255<<10))})
	body := `{"id": "a"}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer upstream.Close()
	document := compiled.Document
	document.Server = upstream.URL
	session, endpoint := connect(t, document, mapLookup(nil), upstream.Client().Transport)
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
	var events struct {
		Result struct {
			Events []struct {
				Name          string
				PayloadSchema map[string]any
			}
		}
	}
	answer(t, wire(t.Context(), endpoint, "events/list", "", map[string]any{}), &events)
	anyObject := map[string]bool{}
	for _, event := range events.Result.Events {
		anyObject[event.Name] = reflect.DeepEqual(event.PayloadSchema, map[string]any{"type": "object"})
	}
	if want := map[string]bool{"changes": true, "small": false}; !reflect.DeepEqual(anyObject, want) {
		t.Fatalf("listed with any object as the payload: %v, want %v", anyObject, want)
	}
	if tool, err := document.Tool("large"); err != nil || len(tool.InputSchema.(json.RawMessage)) < 256<<10 {
		t.Fatalf("a tool lost its large input schema: %v", err)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "large"})
	if err != nil || result.IsError || !reflect.DeepEqual(result.StructuredContent, map[string]any{"id": "a"}) {
		t.Fatalf("a result whose schema is not listed lost its structure: %+v, %v", result, err)
	}
	body = `{"id": 1}`
	if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "large"}); err != nil || !result.IsError {
		t.Fatalf("a result was not checked against a schema that is not listed: %+v, %v", result, err)
	}
}

// TestMissingDefinition loads a model that lacks a definition: each tool whose arguments reach it is refused by name,
// also when an earlier tool reached it through the same definition, and the other tools are still described.
func TestMissingDefinition(t *testing.T) {
	const model = `{"openapi":3,"title":"T","version":"1","server":"https://t.test","inputs":[],
		"definitions":{"Pet":{"type":"object","properties":{"owner":{"$ref":"#/$defs/Owner"}}},"Toy":{"type":"object"}},
		"operations":[
			{"name":"createPet","method":"POST","path":"/pets","inputSchema":{"$ref":"#/$defs/Pet"}},
			{"name":"createToy","method":"POST","path":"/toys","inputSchema":{"$ref":"#/$defs/Toy"}},
			{"name":"updatePet","method":"PUT","path":"/pets","inputSchema":{"$ref":"#/$defs/Pet"}}]}`
	var document om.Document
	if err := json.Unmarshal([]byte(model), &document); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"createPet", "updatePet"} {
		if tool, err := document.Tool(name); err == nil || !strings.Contains(err.Error(), `"Owner"`) {
			t.Errorf("%s was not refused for its missing definition: %+v, %v", name, tool, err)
		}
	}
	if tool, err := document.Tool("createToy"); err != nil || tool == nil {
		t.Errorf("a tool that does not reach the missing definition was refused: %+v, %v", tool, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// requestless returns responses with a nil Request, as minimal http.RoundTripper implementations may.
var requestless = roundTripFunc(func(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
	}, nil
})

func TestRequestlessTransportResponse(t *testing.T) {
	compiled := mustCompile(t, om.OpenAPI{Data: []byte(`{
		"openapi": "3.1.0", "info": {"title": "Ping", "version": "1"}, "servers": [{"url": "https://api.example.com"}],
		"paths": {"/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}}}
	}`)})
	session, _ := connect(t, compiled.Document, nil, requestless)
	if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "ping"}); err != nil || result.IsError {
		t.Fatalf("CallTool(ping) = %+v, %v", result, err)
	}
}

func TestECMA262PatternValidation(t *testing.T) {
	compiled := mustCompile(t, om.OpenAPI{Data: []byte(`{
		"openapi": "3.1.0", "info": {"title": "Search", "version": "1"}, "servers": [{"url": "https://api.example.com"}],
		"paths": {"/search": {"post": {"operationId": "search",
			"requestBody": {"required": true, "content": {"application/json": {"schema": {
				"type": "object", "patternProperties": {"^utm_(?!medium|tt_session$).+$": {"type": "string"}}, "additionalProperties": false
			}}}},
			"responses": {"200": {"description": "ok"}}}}}
	}`)})
	if len(compiled.Omitted) != 0 {
		t.Fatalf("Compile() omitted %v", compiled.Omitted)
	}
	session, _ := connect(t, compiled.Document, nil, requestless)
	if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "search", Arguments: map[string]any{"body": map[string]any{"utm_source": "web"}},
	}); err != nil || result.IsError {
		t.Fatalf("valid ECMA-262 property rejected: %+v, %v", result, err)
	}
	if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "search", Arguments: map[string]any{"body": map[string]any{"utm_medium": "cpc"}},
	}); err != nil || !result.IsError {
		t.Fatalf("disallowed lookahead property accepted: %+v, %v", result, err)
	}
}

// TestDroppedPattern sends a value the document accepts to operations whose schema holds a pattern om drops, where a
// schema that only lost the pattern would refuse it.
func TestDroppedPattern(t *testing.T) {
	const reserved = `{"pattern": "^(?P<reserved>admin)$"}`
	schemas := []string{
		`{"$ref": "#/components/schemas/Reserved"}`,
		`{"not": ` + reserved + `}`,
		`{"not": {"$ref": "#/components/schemas/Reserved"}}`,
		`{"not": {"anyOf": [{"const": "root"}, ` + reserved + `]}}`,
		`{"not": {"not": {"not": ` + reserved + `}}}`,
		`{"if": ` + reserved + `, "then": {"maxLength": 1}}`,
		`{"items": {"type": "string"}, "contains": ` + reserved + `, "minContains": 0, "maxContains": 0}`,
		`{"allOf": [{"minLength": 1}], "oneOf": [` + reserved + `, {"pattern": "^a"}]}`,
	}
	paths := map[string]any{}
	for i, schema := range schemas {
		paths[fmt.Sprintf("/%d", i)] = map[string]any{"post": map[string]any{
			"operationId": fmt.Sprintf("create%d", i),
			"requestBody": map[string]any{"required": true, "content": map[string]any{
				"application/json": map[string]any{"schema": json.RawMessage(schema)},
			}},
			"responses": map[string]any{"204": map[string]any{"description": "created"}},
		}}
	}
	data, err := json.Marshal(map[string]any{
		"openapi": "3.1.0", "info": map[string]any{"title": "Users", "version": "1"},
		"servers":    []any{map[string]any{"url": "https://api.example.com"}},
		"components": map[string]any{"schemas": map[string]any{"Reserved": json.RawMessage(reserved)}},
		"paths":      paths,
	})
	if err != nil {
		t.Fatal(err)
	}
	compiled := mustCompile(t, om.OpenAPI{Data: data})
	if len(compiled.Omitted) != 0 {
		t.Fatalf("Compile() omitted %v", compiled.Omitted)
	}
	caller, err := compiled.Document.Caller(nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: r}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	for i, schema := range schemas {
		body := `"alice"`
		if strings.Contains(schema, "contains") {
			body = `["alice", "bob"]`
		}
		result, err := caller.Call(t.Context(), fmt.Sprintf("create%d", i), json.RawMessage(`{"body": `+body+`}`))
		if err != nil || result.IsError {
			t.Errorf("%s refused %s: %+v, %v", schema, body, result, err)
		}
	}
}

func TestCaller(t *testing.T) {
	if _, err := (om.Document{}).Caller(nil, nil); err == nil {
		t.Fatal("zero Document returned a Caller")
	}
	fixture, err := os.ReadFile("testdata/widgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	compiled := mustCompile(t, om.OpenAPI{Data: fixture})
	lookup := mapLookup(map[string]string{"OM_X_WIDGET_KEY": "test-key"})
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://us.example.test/v1/widgets/abc" || r.Header.Get("X-Widget-Key") != "test-key" {
			t.Fatalf("unexpected request: %s %v", r.URL, r.Header)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`"widget"`)),
			Request:    r,
		}, nil
	})
	caller, err := compiled.Document.Caller(lookup, transport)
	if err != nil {
		t.Fatal(err)
	}
	result, err := caller.Call(t.Context(), "_constructor", json.RawMessage(`{"id":"abc"}`))
	if err != nil || result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != `"widget"` {
		t.Fatalf("Call: result=%+v err=%v", result, err)
	}
	if _, err := caller.Call(t.Context(), "missing", nil); err == nil {
		t.Fatal("Call accepted an unknown tool")
	}
}

func TestJSONMediaTypes(t *testing.T) {
	const api = `openapi: 3.1.1
info: {title: Patches, version: '1'}
servers: [{url: 'https://api.example.test'}]
paths:
  /items/{id}:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    patch: {operationId: mergePatch, requestBody: {required: true, content: {application/merge-patch+json: {schema: {type: [object, 'null'], properties: {name: {type: string}, n: {type: integer}}}}}}}
    get: {operationId: getArticle, responses: {'200': {description: ok, content: {application/vnd.api+json: {schema: {type: object, required: [data], properties: {data: {type: array, items: {type: string}}}}}}}}}
  /rank:
    post: {operationId: preferPlainJSON, requestBody: {required: true, content: {application/merge-patch+json: {schema: {type: object, properties: {fromPatch: {type: string}}}}, application/json: {schema: {type: object, properties: {fromJSON: {type: string}}}}}}}
    put: {operationId: preferSuffixOverForm, requestBody: {required: true, content: {application/x-www-form-urlencoded: {schema: {type: object, properties: {form: {type: string}}}}, application/merge-patch+json: {schema: {type: object, properties: {patch: {type: string}}}}}}}
  /charset: {post: {operationId: withCharset, requestBody: {required: true, content: {'application/json; charset=utf-8': {schema: {type: object, properties: {note: {type: string}}}}}}}}
  /upload: {post: {operationId: uploadMultipart, requestBody: {required: true, content: {multipart/form-data: {schema: {type: object, properties: {meta: {type: object, properties: {id: {type: integer}}}, doc: {type: string, format: binary}}}, encoding: {meta: {contentType: application/vnd.api+json}, doc: {contentType: application/hal+json}}}}}}}
  /form: {post: {operationId: submitForm, requestBody: {required: true, content: {application/x-www-form-urlencoded: {schema: {type: object, properties: {meta: {type: object, properties: {id: {type: integer}}}}}, encoding: {meta: {contentType: application/vnd.api+json}}}}}}}
`
	compiled := mustCompile(t, om.OpenAPI{Data: []byte(api)})
	if len(compiled.Omitted) != 0 {
		t.Fatalf("Compile omitted=%v", compiled.Omitted)
	}
	document := roundTripDocument(t, compiled.Document, `{"openapi":2,`)
	requests := make(chan *http.Request, 10)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured := r.Clone(r.Context())
		captured.Body = io.NopCloser(bytes.NewReader(body))
		requests <- captured
		if r.Method == http.MethodGet {
			if accept := r.Header.Get("Accept"); !strings.Contains(accept, "application/vnd.api+json") && !strings.Contains(accept, "*/*") {
				w.WriteHeader(http.StatusNotAcceptable)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.api+json")
			fmt.Fprint(w, `{"data":["a","b"]}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()
	document.Server = upstream.URL
	caller, err := document.Caller(nil, upstream.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tool, args, ct, body string }{
		{"mergePatch", `{"id":"42","body":{"name":"a&b","n":9007199254740993}}`, "application/merge-patch+json", `{"name":"a&b","n":9007199254740993}`},
		{"mergePatch", `{"id":"42","body":null}`, "application/merge-patch+json", `null`},
		{"preferPlainJSON", `{"body":{"fromJSON":"yes"}}`, "application/json", `{"fromJSON":"yes"}`},
		{"preferSuffixOverForm", `{"body":{"patch":"ok"}}`, "application/merge-patch+json", `{"patch":"ok"}`},
		{"withCharset", `{"body":{"note":"hi"}}`, "application/json", `{"note":"hi"}`},
		{"submitForm", `{"body":{"meta":{"id":9007199254740993}}}`, "application/x-www-form-urlencoded", "meta=%7B%22id%22%3A9007199254740993%7D"},
	} {
		if result, err := caller.Call(t.Context(), tc.tool, json.RawMessage(tc.args)); err != nil || result.IsError {
			t.Fatalf("%s: %+v, %v", tc.tool, result, err)
		}
		req := <-requests
		got, _ := io.ReadAll(req.Body)
		if req.Header.Get("Content-Type") != tc.ct || string(got) != tc.body {
			t.Fatalf("%s sent %q %s, want %q %s", tc.tool, req.Header.Get("Content-Type"), got, tc.ct, tc.body)
		}
	}
	result, err := caller.Call(t.Context(), "getArticle", json.RawMessage(`{"id":"1"}`))
	if raw, mErr := json.Marshal(result.StructuredContent); err != nil || result.IsError || mErr != nil || string(raw) != `{"data":["a","b"]}` {
		t.Fatalf("getArticle: %+v (%s), %v %v", result, raw, err, mErr)
	}
	<-requests
	if result, err := caller.Call(t.Context(), "uploadMultipart", json.RawMessage(`{"body":{"meta":{"id":9007199254740993},"doc":{"self":"/x"}}}`)); err != nil || result.IsError {
		t.Fatalf("uploadMultipart: %+v, %v", result, err)
	}
	reader, err := (<-requests).MultipartReader()
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for part, err := reader.NextPart(); err == nil; part, err = reader.NextPart() {
		data, _ := io.ReadAll(part)
		parts = append(parts, fmt.Sprintf("%s %s %s", part.FormName(), part.Header.Get("Content-Type"), data))
	}
	if want := []string{`doc application/hal+json {"self":"/x"}`, `meta application/vnd.api+json {"id":9007199254740993}`}; !slices.Equal(parts, want) {
		t.Fatalf("multipart parts = %q, want %q", parts, want)
	}
}
