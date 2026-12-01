package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/holon-sh/om"
	"github.com/holon-sh/om/discover"
)

func TestChoose(t *testing.T) {
	target := func(raw string) discover.Target {
		target, err := discover.ParseTarget(raw)
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	offer := func(at, title, api string) discover.Offer {
		o := discover.Offer{URL: target(at), Title: title}
		if api != "" {
			o.API, _ = url.Parse(api)
		}
		return o
	}
	orders := offer("https://api.example/orders.yaml", "Orders", "https://api.example/apis/orders")
	billing := offer("https://api.example/billing.yaml", "", "https://api.example/apis/billing")
	for _, test := range []struct {
		name, target string
		offers       []discover.Offer
		want, err    string
	}{
		{"The target itself", "https://api.example/openapi.yaml",
			[]discover.Offer{offer("https://api.example/openapi.yaml", "", "")}, "https://api.example/openapi.yaml", ""},
		{"The API that is the target, ignoring case and a trailing slash", "HTTPS://API.example/apis/billing/",
			[]discover.Offer{orders, billing, offer("https://api.example/billing-v2.yaml", "", "https://api.example/apis/billing")},
			"https://api.example/billing.yaml", ""},
		{"The only offer", "https://api.example", []discover.Offer{orders}, "https://api.example/orders.yaml", ""},
		{"The target, for compile to judge, when nothing is offered", "https://api.example/swagger.json", nil,
			"https://api.example/swagger.json", ""},
		{"Several, none for the target", "https://api.example/v1", []discover.Offer{orders, billing}, "",
			"https://api.example/v1 publishes 2 OpenAPI descriptions; pass one of:\n" +
				"  https://api.example/orders.yaml (Orders)\n  https://api.example/billing.yaml"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := choose(target(test.target), test.offers)
			if err != nil && err.Error() != test.err || err == nil && (test.err != "" || got.String() != test.want) {
				t.Errorf("choose = %s, %v; want %s, %q", got, err, test.want, test.err)
			}
		})
	}
}

func TestLoadWithoutOffers(t *testing.T) {
	const api = `"info":{"title":"A","version":"1"},"servers":[{"url":"/v1"}],"paths":{"/a":{"get":{"operationId":"a"}}}`
	bodies := map[string]string{
		"/page":         "<!DOCTYPE html><p>Docs</p>",
		"/embedded":     `<!-- docs --><script>const spec = {"openapi":"3.1.0"}</script>`,
		"/status":       `{"status":"ok"}`,
		"/unrecognised": `{` + api + `,"openapi":"3.1.0"}`,
		"/block-scalar": "openapi: >-\n  3.1.0\ninfo: {title: A, version: '1'}\nservers: [{url: /v1}]\npaths: {/a: {get: {operationId: a}}}\n",
		"/swagger":      `{"swagger":"2.0",` + api + `}`,
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := bodies[r.URL.Path]; ok {
			w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	http.DefaultTransport = server.Client().Transport
	for path, want := range map[string]string{ // the error, empty when the target is loaded, for compile to judge
		"/page":         "no OpenAPI document was found at " + server.URL + "/page or advertised by it",
		"/embedded":     "no OpenAPI document was found",
		"/status":       "no OpenAPI document was found",
		"/unrecognised": "",
		"/block-scalar": "",
		"/swagger":      "",
		"/missing":      "answered HTTP 400",
	} {
		source, err := load(t.Context(), server.URL+path)
		if err == nil && (want != "" || string(source.Data) != bodies[path]) || err != nil && (want == "" || !strings.Contains(err.Error(), want)) {
			t.Errorf("load(%s) = %q, %v; want the error %q", path, source.Data, err, want)
		}
	}
}

func TestSourceOf(t *testing.T) {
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
		if _, err := sourceOf(t.Context(), arguments.args, "", arguments.bearer, arguments.header); !errors.Is(err, errUsage) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	source, err := sourceOf(t.Context(), []string{"https://api.test/graphql", operations}, schema, false, "X-Api-Key")
	if want := (om.GraphQL{
		Endpoint:   "https://api.test/graphql",
		Schema:     []byte("type Query { viewer: String }"),
		Operations: map[string][]byte{operations: []byte("query Viewer { viewer }")},
		Credential: om.APIKeyHeader{Name: "X-Api-Key"},
	}); err != nil || !reflect.DeepEqual(source, want) {
		t.Fatalf("a GraphQL source with a schema file: %+v, %v", source, err)
	}
}
