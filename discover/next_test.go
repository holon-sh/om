package discover

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestIsDescription(t *testing.T) {
	for _, test := range []struct {
		body string
		want bool
	}{
		{"openapi: 3.1.0\ninfo: {title: t}", true},
		{`{"openapi": "3.0.3", "paths": {}}`, true},
		{`{"swagger": "2.0"}`, true},
		{"---\nopenapi: 3.2.0\n", true},
		// YAML rejects the duplicate key; JSON takes the last one, as kin-openapi does.
		{`{"openapi": "3.1.0", "info": {}, "info": {}}`, true},
		{`{"linkset": []}`, false},
		{"<!doctype html><title>API</title>", false},
		{"- openapi: 3.1.0", false},
		{"info:\n  openapi: 3.1.0", false},
		{"", false},
	} {
		if got := isDescription([]byte(test.body)); got != test.want {
			t.Errorf("isDescription(%q) = %v, want %v", test.body, got, test.want)
		}
	}
}

func TestParse(t *testing.T) {
	location, err := ParseTarget("https://api.example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	linkset := `{"linkset": [{"anchor": "https://api.example.test/v1", "service-desc": [{"href": "/spec"}]}]}`
	for _, test := range []struct {
		name           string
		status         int
		header         http.Header
		body           string
		links, catalog int
		description    bool
	}{
		{"Description", 200, http.Header{"Content-Type": {"application/yaml"}}, "openapi: 3.1.0", 0, 0, true},
		{"Linkset with profile, any case", 200, http.Header{"Content-Type": {`Application/Linkset+JSON; profile="https://www.rfc-editor.org/info/rfc9727"`}}, linkset, 0, 1, false},
		{"Linkset body under another type", 200, http.Header{"Content-Type": {"application/json"}}, linkset, 0, 0, false},
		{"Malformed linkset", 200, http.Header{"Content-Type": {linksetType}}, "{", 0, 0, false},
		{"Header links on a 404", 404, http.Header{"Link": {"</spec>; rel=service-desc"}}, "", 1, 0, false},
		{"Header links beside a linkset", 200, http.Header{"Content-Type": {linksetType}, "Link": {"</spec>; rel=service-desc"}}, linkset, 1, 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			// fetch reads only a 200 body, so parse never sees another.
			r := parse(response{url: location, status: test.status, header: test.header, body: []byte(test.body)})
			if len(r.links) != test.links || len(r.catalog) != test.catalog || (r.description != nil) != test.description {
				t.Fatalf("parse = %d header links, %d catalog links, description %v", len(r.links), len(r.catalog), r.description != nil)
			}
		})
	}
}

func TestNext(t *testing.T) {
	const host = "https://api.example.test"
	l := func(context, rel, target string) link {
		return link{mustURL(t, context), relation(rel), mustURL(t, target)}
	}
	for _, test := range []struct {
		name    string
		target  string
		links   []link // header
		catalog []link
		want    []string
		choice  []string
	}{
		{name: "Nothing", target: host + "/v1"},
		{name: "Header service-desc in order", target: host + "/v1",
			links: []link{l(host+"/v1", "service-desc", host+"/a.yaml"), l(host+"/v1", "service-desc", host+"/b.yaml")},
			want:  []string{"service-desc " + host + "/a.yaml", "service-desc " + host + "/b.yaml"}},
		{name: "Header api-catalog", target: host + "/v1",
			links: []link{l(host+"/v1", "api-catalog", host+"/catalog")},
			want:  []string{"api-catalog " + host + "/catalog"}},
		{name: "Service-desc before catalog before api-catalog", target: host + "/v1",
			links:   []link{l(host+"/v1", "api-catalog", host+"/other"), l(host+"/v1", "service-desc", host+"/header.yaml")},
			catalog: []link{l(host+"/v1", "service-desc", host+"/listed.yaml")},
			want:    []string{"service-desc " + host + "/header.yaml", "service-desc " + host + "/listed.yaml", "api-catalog " + host + "/other"}},
		{name: "Non-HTTPS target skipped", target: host + "/v1",
			links: []link{l(host+"/v1", "service-desc", "http://api.example.test/spec"), l(host+"/v1", "service-desc", host+"/spec")},
			want:  []string{"service-desc " + host + "/spec"}},
		{name: "Anchor matches the target", target: host + "/apis/orders",
			catalog: []link{l(host+"/apis/billing", "service-desc", host+"/billing.yaml"), l(host+"/apis/orders", "service-desc", host+"/orders.yaml")},
			want:    []string{"service-desc " + host + "/orders.yaml"}},
		{name: "Anchor matches despite host case and trailing slash", target: host + "/apis/orders",
			catalog: []link{l("HTTPS://API.Example.TEST/apis/orders/", "service-desc", host+"/orders.yaml"), l(host+"/apis/billing", "service-desc", host+"/billing.yaml")},
			want:    []string{"service-desc " + host + "/orders.yaml"}},
		{name: "Path case matters", target: host + "/apis/orders",
			catalog: []link{l(host+"/APIs/orders", "service-desc", host+"/orders.yaml")},
			choice:  []string{host + "/APIs/orders"}},
		{name: "Several service-desc for the API in order", target: host + "/apis/orders",
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.html"), l(host+"/apis/orders", "service-desc", host+"/orders.yaml")},
			want:    []string{"service-desc " + host + "/orders.html", "service-desc " + host + "/orders.yaml"}},
		{name: "Only API at the root", target: host,
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml")},
			want:    []string{"service-desc " + host + "/orders.yaml"}},
		{name: "Only API at the root slash", target: host + "/",
			catalog: []link{l(host+"/.well-known/api-catalog", "item", host+"/apis/orders")},
			want:    []string{"item " + host + "/apis/orders"}},
		{name: "Item only API is requested", target: host + "/apis/orders",
			catalog: []link{l(host+"/.well-known/api-catalog", "item", host+"/apis/billing"), l(host+"/.well-known/api-catalog", "item", host+"/apis/orders")},
			want:    []string{"item " + host + "/apis/orders"}},
		{name: "Item with service-desc uses service-desc", target: host + "/apis/orders",
			catalog: []link{l(host+"/.well-known/api-catalog", "item", host+"/apis/orders"), l(host+"/apis/orders", "service-desc", host+"/orders.yaml")},
			want:    []string{"service-desc " + host + "/orders.yaml"}},
		{name: "Matched context's items are other APIs", target: host + "/apis/orders",
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml"), l(host+"/apis/orders", "item", host+"/apis/orders/v2")},
			want:    []string{"service-desc " + host + "/orders.yaml"}},
		{name: "Several APIs at the root", target: host,
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml"), l(host+"/apis/billing", "service-desc", host+"/billing.yaml")},
			choice:  []string{host + "/apis/billing", host + "/apis/orders"}},
		{name: "One unmatched API off the root", target: host + "/v1",
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml")},
			choice:  []string{host + "/apis/orders"}},
		{name: "Nested catalogs when nothing matches", target: host + "/v1",
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml"), l(host+"/catalog", "api-catalog", host+"/a"), l(host+"/catalog", "api-catalog", host+"/b")},
			want:    []string{"api-catalog " + host + "/a", "api-catalog " + host + "/b"}},
		{name: "Nested catalogs ignored on a match", target: host + "/apis/orders",
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml"), l(host+"/catalog", "api-catalog", host+"/a")},
			want:    []string{"service-desc " + host + "/orders.yaml"}},
		{name: "Header links win over a choice", target: host,
			links:   []link{l(host, "api-catalog", host+"/other")},
			catalog: []link{l(host+"/apis/orders", "service-desc", host+"/orders.yaml"), l(host+"/apis/billing", "service-desc", host+"/billing.yaml")},
			want:    []string{"api-catalog " + host + "/other"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			target, err := ParseTarget(test.target)
			if err != nil {
				t.Fatal(err)
			}
			got, err := next(target, resource{location: target, links: test.links, catalog: test.catalog})
			var choice *ChoiceError
			if errors.As(err, &choice) {
				var apis []string
				for _, api := range choice.APIs {
					apis = append(apis, api.String())
				}
				if !slices.Equal(apis, test.choice) {
					t.Fatalf("choice %q, want %q", apis, test.choice)
				}
				return
			}
			if err != nil || test.choice != nil {
				t.Fatalf("err = %v, want choice %q", err, test.choice)
			}
			var rendered []string
			for _, step := range got {
				rendered = append(rendered, string(step.Via)+" "+step.URL.String())
			}
			if !slices.Equal(rendered, test.want) {
				t.Fatalf("next = %q, want %q", rendered, test.want)
			}
		})
	}
}

func TestChoiceErrorMessage(t *testing.T) {
	target, _ := ParseTarget("https://example.com")
	err := &ChoiceError{Target: target, APIs: []*url.URL{mustURL(t, "https://example.com/apis/billing"), mustURL(t, "https://example.com/apis/orders")}}
	const want = "https://example.com publishes 2 APIs; pass one of:\n  https://example.com/apis/billing\n  https://example.com/apis/orders"
	if err.Error() != want {
		t.Errorf("Error() = %q", err.Error())
	}
}
