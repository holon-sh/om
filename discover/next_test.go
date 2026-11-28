package discover

import (
	"errors"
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
			got, err := next(target, resource{links: test.links, catalog: test.catalog})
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
