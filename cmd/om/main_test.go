package main

import (
	"net/url"
	"testing"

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
