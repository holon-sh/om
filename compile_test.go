package om_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/om"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCompile(t *testing.T) {
	data, err := os.ReadFile("testdata/widgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	document, omitted := compiled.Document, compiled.Omitted
	if document.Title != "Widgets" || document.Version != "1" {
		t.Fatalf("wrong identity: %s, %s", document.Title, document.Version)
	}
	if document.Server != "https://{OM_REGION}.example.test/v1" {
		t.Fatalf("server: %s", document.Server)
	}
	if len(document.Inputs) != 2 {
		t.Fatalf("inputs: %+v", document.Inputs)
	}
	region, key := document.Inputs[0], document.Inputs[1]
	if region.Name != "OM_REGION" || region.Default == nil || *region.Default != "us" || !slices.Equal(region.Choices, []string{"us", "eu"}) {
		t.Fatalf("region input: %+v", region)
	}
	if key.Name != "OM_X_WIDGET_KEY" || key.Default != nil {
		t.Fatalf("key input: %+v", key)
	}
	if len(omitted) != 0 {
		t.Fatalf("omissions: %+v", omitted)
	}
	if model, err := json.Marshal(document); err != nil || !bytes.HasPrefix(model, []byte(`{"openapi":3,`)) {
		t.Fatalf("a model whose operations name servers of their own was not written in OpenAPI format 3: %v", err)
	}
}

func TestDocumentBoundary(t *testing.T) {
	const api = `
info: {title: Widgets, version: '1'}
servers: [{url: '../v2'}]
paths:
  /widgets:
    get:
      operationId: listWidgets
      responses:
        '200': {description: ok}
components:
  schemas:
    Unused: {type: string, enum: [a], default: b, pattern: '(a)\1'}
`
	base := &url.URL{Scheme: "https", Host: "spec.example.test:8443", Path: "/api/specs/openapi.yaml"}
	for server, want := range map[string]string{
		"'../v2'": "https://spec.example.test:8443/api/v2",
		"'{base}/v2', variables: {base: {default: beta}}": "https://spec.example.test:8443/api/specs/{OM_BASE}/v2",
		"'https://{username}.gigantic-server.com:{port}/{basePath}', variables: {username: {default: demo}, port: {default: '8443'}, basePath: {default: v2}}": "https://{OM_USERNAME}.gigantic-server.com:{OM_PORT}/{OM_BASEPATH}",
		"'{scheme}://example.test:{port}', variables: {scheme: {default: https}, port: {default: '8443'}}":                                                     "{OM_SCHEME}://example.test:{OM_PORT}",
	} {
		compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte("openapi: '3.1.1'" + strings.Replace(api, "'../v2'", server, 1)), Location: base})
		if err != nil || compiled.Document.Server != want {
			t.Fatalf("server %s: %s, want %s: %v", server, compiled.Document.Server, want, err)
		}
	}
	for _, test := range []struct{ name, doc string }{
		{"No version", api},
		{"No info", "openapi: '3.1.1'" + strings.Replace(api, "info:", "x-info:", 1)},
		{"HTTP server", "openapi: '3.1.1'" + strings.Replace(api, "../v2", "http://example.test", 1)},
		{"Port default out of range", "openapi: '3.1.1'" + strings.Replace(api, "'../v2'", "'https://example.test:{port}', variables: {port: {default: '65536'}}", 1)},
		{"No tools", "openapi: '3.1.1'" + strings.Replace(api, "get:\n", "trace:\n", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(test.doc), Location: base}); err == nil {
				t.Fatal("compiled a document outside the boundary")
			}
		})
	}
}

// TestSwagger compiles a Swagger 2.0 document, read as JSON and as YAML: its host and basePath are the server, and a
// body parameter's schema is the tool's input.
func TestSwagger(t *testing.T) {
	const doc = `{"swagger": "2.0", "info": {"title": "Widgets", "version": "1"}, "host": "api.example.test",
		"basePath": "/v1", "consumes": ["application/json"],
		"paths": {"/widgets": {"post": {"operationId": "createWidget", "responses": {"200": {"description": "ok"}},
			"parameters": [{"in": "body", "name": "widget", "required": true, "schema": {"$ref": "#/definitions/Widget"}}]}}},
		"definitions": {"Widget": {"type": "object", "properties": {"name": {"type": "string", "pattern": "^w"}}}}}`
	for name, data := range map[string]string{"JSON": doc, "YAML": "# Widgets\n" + doc} {
		t.Run(name, func(t *testing.T) {
			compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(data)})
			if err != nil || compiled.Document.Server != "https://api.example.test/v1" {
				t.Fatalf("server %q: %v", compiled.Document.Server, err)
			}
			tool, err := compiled.Document.Tool("createWidget")
			if err != nil || tool == nil || !strings.Contains(string(tool.InputSchema.(json.RawMessage)), "^w") {
				t.Fatalf("createWidget: %+v, %v", tool, err)
			}
		})
	}
}

// TestReferences compiles a description split over documents that reference one another by relative URL, by absolute
// path, and back into the first, and refuses references om may not read.
func TestReferences(t *testing.T) {
	const api = `openapi: 3.0.3
info: {title: Pets, version: '1'}
servers: [{url: /v1}]
paths:
  /pets/{id}:
    parameters: [{$ref: 'common/parameters.yaml#/id'}]
    get:
      operationId: getPet
      responses:
        '200':
          description: ok
          content: {application/json: {schema: {$ref: schemas/pet.json}}, text/event-stream: {itemSchema: {$ref: schemas/pet.json}}}
components:
  schemas:
    Name: {type: string}
`
	site := map[string]string{
		"/api/common/parameters.yaml": "id: {name: id, in: path, required: true, schema: {$ref: '/api/schemas/pet.json#/properties/id'}}",
		"/api/schemas/pet.json":       `{"type": "object", "properties": {"id": {"type": "integer"}, "name": {"$ref": "../openapi.yaml?v=1#/components/schemas/Name"}}}`,
	}
	requested := map[string]int{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested[r.URL.Path]++
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "om") {
			t.Errorf("User-Agent %q", r.Header.Get("User-Agent"))
		}
		body, found := site[r.URL.Path]
		if !found {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	location, err := url.Parse(server.URL + "/api/openapi.yaml?v=1")
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(api), Location: location, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled.Omitted) != 0 {
		t.Fatalf("omitted %v", compiled.Omitted)
	}
	tool, err := compiled.Document.Tool("getPet")
	if err != nil || tool == nil || !strings.Contains(string(tool.InputSchema.(json.RawMessage)), "integer") {
		t.Fatalf("getPet: %+v, %v", tool, err)
	}
	if !reflect.DeepEqual(requested, map[string]int{"/api/common/parameters.yaml": 1, "/api/schemas/pet.json": 1}) {
		t.Fatalf("requested %v", requested)
	}
	unlocated := strings.NewReplacer("/v1", "https://api.example.test", "{$ref: schemas/pet.json}", "{$ref: '#/components/schemas/Pet'}",
		"{$ref: 'common/parameters.yaml#/id'}", "{name: id, in: path, required: true, schema: {type: integer}}",
		"Name: {type: string}", "Pet: {$ref: '"+server.URL+"/api/schemas/pet.json#/properties/id'}").Replace(api)
	if _, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(unlocated), Transport: transport}); err != nil {
		t.Fatalf("a document of unknown location with absolute references: %v", err)
	}
	for _, test := range []struct {
		name      string
		ref       string // replaces the parameters reference
		location  *url.URL
		transport http.RoundTripper
		says      []string
	}{
		{"No location", "common/parameters.yaml#/id", nil, transport, []string{`"common/parameters.yaml#/id"`, "location"}},
		{"No transport", "common/parameters.yaml#/id", location, nil, []string{server.URL + "/api/common/parameters.yaml", "transport"}},
		{"A file from a URL", "file:///etc/hosts#/id", location, transport, []string{"file:///etc/hosts", "HTTPS"}},
		{"HTTP", "http://example.test/parameters.yaml#/id", location, transport, []string{"http://example.test/parameters.yaml", "HTTPS"}},
		{"Missing", "missing.yaml#/id", location, transport, []string{server.URL + "/api/missing.yaml", "404"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			doc := strings.Replace(api, "common/parameters.yaml#/id", test.ref, 1)
			_, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(doc), Location: test.location, Transport: test.transport})
			if err == nil {
				t.Fatal("compiled a reference om may not read")
			}
			for _, says := range test.says {
				if !strings.Contains(err.Error(), says) {
					t.Errorf("the error does not say %q: %v", says, err)
				}
			}
		})
	}
}

func TestOmissions(t *testing.T) {
	for _, test := range []struct {
		name    string
		doc     string
		omitted string
	}{
		{
			"tool name already used",
			`paths:
  /first:
    get:
      operationId: "get:first"
  /second:
    get:
      operationId: "get/first"
`,
			"GET /second",
		},
		{
			"tool name of an operation left out",
			`paths:
  /first:
    get:
      operationId: "get:first"
      parameters: [{name: id, in: query, schema: {type: unknown}}]
  /second:
    get:
      operationId: "get/first"
`,
			"GET /first",
		},
		{
			"credential and server variable share an environment variable",
			`paths:
  /first:
    get:
      security: [{api_key: []}]
  /second:
    get: {}
components:
  securitySchemes:
    api_key: {type: apiKey, name: Api-Key, in: header}
`,
			"GET /first",
		},
		{
			"path server over HTTP",
			`paths:
  /first:
    servers: [{url: 'http://files.example.test'}]
    get: {}
  /second:
    get:
      servers: [{url: 'https://files.example.test'}]
`,
			"GET /first",
		},
		{
			"operation server that gives a server variable another default",
			`paths:
  /first:
    get:
      servers: [{url: 'https://{api-key}.files.example.test', variables: {api-key: {default: us}}}]
  /second:
    get:
      servers: [{url: 'https://{api-key}.files.example.test', variables: {api-key: {default: eu}}}]
`,
			"GET /first",
		},
		{
			"parameters in different locations whose names map to one tool argument",
			`paths:
  /first:
    get:
      parameters:
        - {name: 'rel[owner]', in: query, schema: {type: string}}
        - {name: rel_owner_, in: header, schema: {type: string}}
  /second:
    get:
      parameters: [{name: 'rel[owner]', in: query, schema: {type: string}}]
`,
			"GET /first",
		},
		{
			"parameter named body beside a request body",
			`paths:
  /first:
    post:
      parameters: [{name: body, in: query, schema: {type: string}}]
      requestBody: {content: {application/json: {schema: {type: object}}}}
  /second:
    get: {}
`,
			"POST /first",
		},
		{
			"request body of a media type om does not send, unless a GET leaves it out",
			`paths:
  /first:
    get:
      requestBody: {required: true, content: {application/*: {}, 'application/*+json': {schema: {type: object}}, 'application/+json': {schema: {type: object}}}}
  /second:
    get:
      requestBody: {content: {application/*: {}}}
`,
			"GET /first",
		},
		{
			"form body property in a style om does not send",
			`paths:
  /first:
    post:
      requestBody: {content: {application/x-www-form-urlencoded: {encoding: {tags: {style: pipeDelimited}}}}}
  /second:
    post:
      requestBody: {content: {application/x-www-form-urlencoded: {encoding: {tags: null}}}}
`,
			"POST /first",
		},
		{
			"form body property of a content type om does not send, unless no property can be in the form",
			`paths:
  /first:
    post:
      requestBody: {content: {application/x-www-form-urlencoded: {encoding: {icon: {contentType: image/png}}}}}
  /second:
    post:
      requestBody: {content: {application/json: {}, application/x-www-form-urlencoded: {encoding: {icon: {contentType: image/png}}}}}
    delete:
      requestBody: {content: {application/x-www-form-urlencoded: {schema: {type: object, additionalProperties: false}, encoding: {icon: {contentType: image/png}}}}}
`,
			"POST /first",
		},
		{
			"OAuth schemes that name no authorization server",
			`paths:
  /first:
    get:
      security: [{none: []}, {relative: []}, {elsewhere: []}, {wrong: []}, {disagree: []}, {http: []}, {templated: []}, {bad-metadata: []}]
  /second:
    get: {}
components:
  securitySchemes:
    none: {type: oauth2, flows: {implicit: {authorizationUrl: 'https://none.example.test/authorize', scopes: {}}}}
    relative: {type: openIdConnect, openIdConnectUrl: '/.well-known/openid-configuration'}
    elsewhere: {type: openIdConnect, openIdConnectUrl: 'https://id.example.test/openid-configuration'}
    wrong: {type: oauth2, flows: {authorizationCode: {authorizationUrl: 'https://auth.example.test/other', tokenUrl: 'https://as.example.test/oauth/token', scopes: {}}}}
    disagree: {type: oauth2, flows: {implicit: {authorizationUrl: 'https://auth.example.test/other', scopes: {}}, authorizationCode: {authorizationUrl: 'https://auth.example.test/authorize', tokenUrl: 'https://as.example.test/oauth/token', scopes: {}}}}
    http: {type: oauth2, flows: {clientCredentials: {tokenUrl: 'http://eu.example.test/oauth/token', scopes: {}}}}
    templated: {type: oauth2, flows: {clientCredentials: {tokenUrl: '/oauth/token', scopes: {}}}}
    bad-metadata: {type: oauth2, oauth2MetadataUrl: 'https://as.example.test/not-well-known', flows: {clientCredentials: {tokenUrl: 'https://as.example.test/oauth/token', scopes: {}}}}
`,
			"GET /first",
		},
		{
			"OAuth 2.0 scheme named like another scheme's credential",
			`paths:
  /first:
    get:
      security: [{login: []}]
  /second:
    get:
      security: [{login_USERNAME: []}]
components:
  securitySchemes:
    login: {type: http, scheme: basic}
    login_USERNAME: {type: oauth2, oauth2MetadataUrl: 'https://as.example.test/.well-known/oauth-authorization-server', flows: {}}
    username: {type: http, scheme: bearer}
`,
			"GET /second",
		},
		{
			"API key in a header om sets itself",
			`paths:
  /first:
    get:
      security: [{accept-key: []}, {content-type-key: []}]
  /second:
    get: {}
components:
  securitySchemes:
    accept-key: {type: apiKey, name: aCcEpT, in: header}
    content-type-key: {type: apiKey, name: content-TYPE, in: header}
`,
			"GET /first",
		},
		{
			"HTTP method om does not send, unlike QUERY and copy",
			`paths:
  /first:
    trace: {}
  /second:
    query:
      requestBody: {content: {application/json: {}}}
    additionalOperations:
      copy: {}
`,
			"TRACE /first",
		},
		{
			"path that does not begin with a slash",
			`paths:
  '@evil.test/x':
    get: {}
  /second:
    get: {}
`,
			"GET @evil.test/x",
		},
		{
			"unsupported document schema dialect",
			`jsonSchemaDialect: https://example.test/dialect
paths:
  /first:
    get:
      parameters: [{name: q, in: query, schema: {type: string}}]
  /second:
    get: {}
`,
			"GET /first",
		},
		{
			"a definition that is not a schema, reached by a keyword that validates nothing",
			`paths:
  /first:
    get:
      responses: {'200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Unsound'}}}}}
  /second:
    get:
      responses: {'200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Pet Shop/items'}}}}}
components:
  schemas:
    Unsound: {$defs: {unused: {$ref: '#/components/schemas/Invalid'}}, items: {$ref: '#/components/schemas/Pet Shop'}}
    Pet Shop: {items: {type: string}}
    Invalid: {type: unknown}
`,
			"GET /first",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := fmt.Sprintf(`openapi: '3.2.0'
info: {title: Test, version: '1'}
servers:
  - url: 'https://{api-key}.example.test'
    variables:
      api-key: {default: eu}
%s`, test.doc)
			compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(document), Transport: oauthMetadata})
			if err != nil {
				t.Fatal(err)
			}
			var omitted []string
			for _, omission := range compiled.Omitted {
				omitted = append(omitted, omission.Operation)
			}
			if !slices.Equal(omitted, []string{test.omitted}) {
				t.Fatalf("omitted %q, want [%q]", omitted, test.omitted)
			}
		})
	}
}

func TestInputNames(t *testing.T) {
	for _, test := range []struct {
		name, doc string
		inputs    []string
	}{
		{"named after where the credential goes, for a basic and a bearer scheme alike", `
  /basic: {get: {security: [{basic: []}]}}
  /bearer: {get: {security: [{bearer: []}]}}
components:
  securitySchemes:
    basic: {type: http, scheme: basic}
    bearer: {type: http, scheme: bearer}
`, []string{"OM_PASSWORD", "OM_TOKEN", "OM_USERNAME"}},
		{"after the scheme, when another declared scheme sends a token too", `
  /items: {get: {security: [{user: []}]}}
components:
  securitySchemes:
    user: {type: http, scheme: bearer}
    admin: {type: openIdConnect, openIdConnectUrl: 'https://id.example.test/.well-known/openid-configuration'}
`, []string{"OM_USER"}},
		{"after the scheme, when another scheme is named like its API key", `
  /items: {get: {security: [{key: [], region: []}]}}
components:
  securitySchemes:
    key: {type: apiKey, name: Region, in: header}
    region: {type: http, scheme: bearer}
`, []string{"OM_KEY", "OM_TOKEN"}},
		{"after the scheme, when an operation's server variable is named like its username", `
  /items:
    get:
      security: [{basic: []}]
  /other:
    get:
      servers: [{url: 'https://{username}.example.test', variables: {username: {default: me}}}]
components:
  securitySchemes:
    basic: {type: http, scheme: basic}
`, []string{"OM_BASIC_PASSWORD", "OM_BASIC_USERNAME", "OM_USERNAME"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := "openapi: 3.2.0\ninfo: {title: Test, version: '1'}\nservers: [{url: 'https://api.example.test'}]\npaths:" + test.doc
			compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(document)})
			if err != nil {
				t.Fatal(err)
			}
			var inputs []string
			for _, input := range compiled.Document.Inputs {
				inputs = append(inputs, input.Name)
			}
			if !slices.Equal(inputs, test.inputs) || len(compiled.Omitted) != 0 {
				t.Fatalf("inputs %q, omitted %v; want inputs %q", inputs, compiled.Omitted, test.inputs)
			}
		})
	}
}

func TestSecuritySchemes(t *testing.T) {
	const api = `openapi: 3.2.0
info: {title: Test, version: '1'}
servers: [{url: 'https://api.example.test'}]
paths:
  /items:
    get:
      security: [{sign-in: [items.read]}]
    post:
      security: [{sign-in: [items.write]}]
components:
  securitySchemes:
    sign-in: %s
`
	oauth := func(issuer string) []om.Input {
		return []om.Input{{Name: "OM_TOKEN", Authorization: &om.Authorization{Issuer: issuer, Scopes: []string{"items.read", "items.write"}}}}
	}
	accessToken := map[string]string{"OM_TOKEN": "access-token"}
	basic := []om.Input{{Name: "OM_PASSWORD"}, {Name: "OM_USERNAME"}}
	for _, test := range []struct {
		name, scheme string
		inputs       []om.Input
		values       map[string]string
		sent         string
	}{
		{"OAuth 2.0", `{type: oauth2, oauth2MetadataUrl: 'https://as.example.test/.well-known/oauth-authorization-server/tenant', flows: {}}`,
			oauth("https://as.example.test/tenant"), accessToken, "Bearer access-token"},
		{"OAuth 2.0, discovered", `{type: oauth2, flows: {authorizationCode: {authorizationUrl: 'https://auth.example.test/authorize', tokenUrl: 'https://as.example.test/oauth/token', scopes: {}}}}`,
			oauth("https://as.example.test"), accessToken, "Bearer access-token"},
		{"OAuth 2.0, discovered at parent path", `{type: oauth2, flows: {implicit: {authorizationUrl: '/login/oauth/authorize', scopes: {}}, authorizationCode: {authorizationUrl: 'https://api.example.test/login/oauth/authorize', tokenUrl: '/login/oauth/token', scopes: {}}}}`,
			oauth("https://api.example.test/login/oauth/"), accessToken, "Bearer access-token"},
		{"OpenID Connect", `{type: openIdConnect, openIdConnectUrl: 'https://id.example.test/tenant/.well-known/openid-configuration'}`,
			oauth("https://id.example.test/tenant"), accessToken, "Bearer access-token"},
		{"Basic, empty password", `{type: http, scheme: basic}`, basic, map[string]string{"OM_USERNAME": "key", "OM_PASSWORD": ""}, "Basic a2V5Og=="},
		{"Basic, password not set", `{type: http, scheme: basic}`, basic, map[string]string{"OM_USERNAME": "key"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(fmt.Sprintf(api, test.scheme)), Transport: oauthMetadata})
			if err != nil {
				t.Fatal(err)
			}
			document := compiled.Document
			if !reflect.DeepEqual(document.Inputs, test.inputs) {
				t.Fatalf("inputs %+v, want %+v", document.Inputs, test.inputs)
			}
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, r.Header.Get("Authorization"))
			}))
			defer upstream.Close()
			document.Server = upstream.URL
			lookup := func(_ context.Context, name string) (string, bool) {
				value, set := test.values[name]
				return value, set
			}
			session, _ := connect(t, document, lookup, upstream.Client().Transport)
			called := 0
			for tool, err := range session.Tools(t.Context(), nil) {
				if err != nil {
					t.Fatal(err)
				}
				called++
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool.Name})
				if err != nil || result.IsError != (test.sent == "") {
					t.Fatalf("%s: %+v, %v", tool.Name, result, err)
				}
				if got := result.Content[0].(*mcp.TextContent).Text; !result.IsError && got != test.sent {
					t.Fatalf("%s sent Authorization %q, want %q", tool.Name, got, test.sent)
				}
			}
			if called != 2 {
				t.Fatalf("called %d tools, want both operations", called)
			}
		})
	}
}

// oauthMetadata serves canned authorization server metadata JSON by URL and 404 for any other.
var oauthMetadata = metadata{
	"https://as.example.test/.well-known/oauth-authorization-server":        `{"issuer": "https://as.example.test", "authorization_endpoint": "https://auth.example.test/authorize", "token_endpoint": "https://as.example.test/oauth/token"}`,
	"https://api.example.test/login/oauth/.well-known/openid-configuration": `{"issuer": "https://api.example.test/login/oauth/", "authorization_endpoint": "https://api.example.test/login/oauth/authorize", "token_endpoint": "https://api.example.test/login/oauth/token"}`,
	"https://eu.example.test/.well-known/oauth-authorization-server":        `{"issuer": "https://eu.example.test", "token_endpoint": "https://eu.example.test/oauth/token"}`,
}

type metadata map[string]string

func (m metadata) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, m[r.URL.String()]
	if body == "" {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestResponses(t *testing.T) {
	const api = `openapi: 3.1.1
info: {title: Pets, version: '1'}
servers: [{url: 'https://pets.example.test'}]
paths:
  /pets:
    get:
      operationId: listPets
      responses:
        '200': {description: ok, content: {application/json: {schema: {type: array, items: {$ref: '#/components/schemas/Pet'}}}}}
        '206': {description: as they change, content: {text/event-stream: {}}}
        '404': {description: missing, content: {application/json: {schema: {$ref: '#/components/schemas/Error'}}}}
    head:
      operationId: checkPets
      responses:
        '200': {description: ok, content: {application/json: {schema: {type: array, items: {$ref: '#/components/schemas/Pet'}}}}}
    post:
      operationId: createPet
      responses:
        '200': {description: existing, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}, text/plain: {schema: {type: string}}, text/csv: null}}
        '201': {description: created, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}, 'text/plain; charset=utf-8': {schema: {$ref: '#/components/schemas/Pet'}}}}
        '202': {description: queued, content: {application/json: {schema: {$ref: '#/components/schemas/Job'}}}}
  /pets/{id}:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    put:
      operationId: replacePet
      responses:
        '200': {description: replaced, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}}}
        '204': {description: unchanged}
    delete:
      operationId: deletePet
      responses:
        '204': {description: deleted}
    patch:
      operationId: touchPet
      responses:
        '200': {description: anything, content: {application/json: {schema: true}}}
    get:
      operationId: getPetPhoto
      responses:
        '200': {description: photo, content: {image/png: {}}}
        '203': {description: cached, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}}}
  /pets/{id}/page:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    get:
      operationId: getPetPage
      responses:
        '200': {description: page, content: {'text/html; charset=utf-8': {schema: {type: string, minLength: 1}}, text/csv: {schema: {$id: 'https://pets.example.test/csv', type: string}}, application/json: {schema: {$ref: '#/components/schemas/Pet'}}}}
  /pets/{id}/card:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    get:
      operationId: getPetCard
      responses:
        '200': {description: card, content: {application/vnd.api+json: {schema: {$ref: '#/components/schemas/Pet'}}}}
    post:
      operationId: updatePetCard
      responses:
        '200': {description: ok, content: {'application/json; charset=utf-8': {schema: {$ref: '#/components/schemas/Job'}}, application/hal+json: {schema: {$ref: '#/components/schemas/Pet'}}}}
    put:
      operationId: wildcardPetCard
      responses:
        '200': {description: range, content: {'application/*+json': {schema: {$ref: '#/components/schemas/Pet'}}}}
components:
  schemas:
    Pet: {type: object, required: [name, secret], properties: {name: {type: string}, secret: {type: string, writeOnly: true}, owner: {$ref: '#/components/schemas/Owner'}}}
    Owner: {type: object, properties: {name: {type: string}}}
    Job: {type: object, properties: {id: {type: integer}}}
    Error: {type: object, properties: {message: {type: string}}}
`
	compiled, err := om.Compile(t.Context(), om.OpenAPI{Data: []byte(api)})
	if err != nil {
		t.Fatal(err)
	}
	tools, err := compiled.Document.Tools("")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, tool := range tools.Tools {
		if tool.OutputSchema == nil {
			continue
		}
		var schema any
		if err := json.Unmarshal(tool.OutputSchema.(json.RawMessage), &schema); err != nil {
			t.Fatal(err)
		}
		got[tool.Name] = schema
	}
	const pet = `"Pet": {"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}, "secret": {"type": "string", "writeOnly": true}, "owner": {"$ref": "#/$defs/Owner"}}},
    "Owner": {"type": "object", "properties": {"name": {"type": "string"}}}`
	var want map[string]any
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{
  "listPets": {"type": "array", "items": {"$ref": "#/$defs/Pet"}, "$defs": {%[1]s}},
  "createPet": {"anyOf": [{"$ref": "#/$defs/Pet"}, {"$ref": "#/$defs/Job"}], "$defs": {%[1]s,
    "Job": {"type": "object", "properties": {"id": {"type": "integer"}}}}},
  "replacePet": {"anyOf": [{"$ref": "#/$defs/Pet"}, {"type": "null"}], "$defs": {%[1]s}},
  "getPetPage": {"anyOf": [{"$ref": "#/$defs/Pet"}, {"type": "string", "minLength": 1}], "$defs": {%[1]s}},
  "getPetCard": {"$ref": "#/$defs/Pet", "$defs": {%[1]s}},
  "updatePetCard": {"$ref": "#/$defs/Job", "$defs": {"Job": {"type": "object", "properties": {"id": {"type": "integer"}}}}}
}`, pet)), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("output schemas %v", got)
	}
}
