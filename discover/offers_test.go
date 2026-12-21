package discover_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/holon-sh/om/discover"
)

// accept is the Accept header every discovery request sends.
const accept = "application/openapi+json, application/openapi+yaml, application/linkset+json, */*;q=0.1"

const (
	a       = "https://api.example"
	yaml    = "# Widgets\nopenapi: '3.1.1'\ninfo: {title: Widgets, version: '1'}\npaths: {}\n"
	profile = `application/linkset+json; profile="https://www.rfc-editor.org/info/rfc9727"`
)

// reply is a canned response: 200 unless status says otherwise, or 302 to location.
type reply struct {
	status      int
	contentType string
	link        string
	location    string
	body        string
	padding     int  // spaces after body
	unreachable bool // the request fails
	hang        bool // the request ends the context and waits for it
}

// site answers requests from routes, keyed by URL, and 404 to any other. It fails the test on a request that breaks
// a rule every request keeps: the Accept header, om's User-Agent, at most 8 requests, and none twice.
type site struct {
	t        *testing.T
	accept   string
	routes   map[string]reply
	cancel   context.CancelFunc
	requests []string
	read     int // padding bytes read
}

func (s *site) RoundTrip(r *http.Request) (*http.Response, error) {
	u := r.URL.String()
	if slices.Contains(s.requests, u) {
		s.t.Errorf("requested %s twice", u)
	}
	if s.requests = append(s.requests, u); len(s.requests) > 8 {
		s.t.Errorf("request %d, to %s", len(s.requests), u)
	}
	if got := r.Header.Values("Accept"); !slices.Equal(got, []string{s.accept}) {
		s.t.Errorf("%s sent Accept %q, want %q", u, got, s.accept)
	}
	if got := r.UserAgent(); !strings.HasPrefix(got, "om") {
		s.t.Errorf("%s sent User-Agent %q", u, got)
	}
	route, found := s.routes[u]
	switch {
	case !found:
		route.status = http.StatusNotFound
	case route.unreachable:
		return nil, errors.New("unreachable")
	case route.hang:
		s.cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	case route.location != "":
		route.status = http.StatusFound
	}
	header := http.Header{"Content-Type": {route.contentType}, "Link": {route.link}, "Location": {route.location}}
	body := io.MultiReader(strings.NewReader(route.body), io.LimitReader(spaces{&s.read}, int64(route.padding)))
	return &http.Response{StatusCode: cmp.Or(route.status, http.StatusOK), Header: header, Body: io.NopCloser(body), Request: r}, nil
}

type spaces struct{ read *int }

func (s spaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	*s.read += len(p)
	return len(p), nil
}

func target(t *testing.T, raw string) discover.Target {
	t.Helper()
	target, err := discover.ParseTarget(raw)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// offers runs Offers for raw against routes and renders each offer as its URL, its quoted title when it has one, and
// "for" its API when it has one. It fails the test when more than 64 KiB of padding was read.
func offers(t *testing.T, raw string, routes map[string]reply) ([]string, *site) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &site{t: t, accept: accept, routes: routes, cancel: cancel}
	var rendered []string
	for _, offer := range discover.Offers(ctx, s, target(t, raw)) {
		r := offer.URL.String()
		if offer.Title != "" {
			r += " " + strconv.Quote(offer.Title)
		}
		if offer.API != nil {
			r += " for " + offer.API.String()
		}
		rendered = append(rendered, r)
	}
	if s.read > 64<<10 {
		t.Errorf("read %d bytes of padding", s.read)
	}
	return rendered, s
}

func described(urls ...string) map[string]reply {
	routes := map[string]reply{}
	for _, u := range urls {
		routes[u] = reply{body: yaml}
	}
	return routes
}

func with(routes map[string]reply, u string, r reply) map[string]reply {
	routes[u] = r
	return routes
}

func fixture(t *testing.T, name string) reply {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return reply{contentType: profile, body: string(data)}
}

// TestOffers covers description sniffing, Link headers, API catalogs (including the informative examples of
// [RFC 9727 Appendix A]), redirects, budgets, and fallback entry documents.
//
// [RFC 9727 Appendix A]: https://www.rfc-editor.org/rfc/rfc9727.html#appendix-A
func TestOffers(t *testing.T) {
	var crowded []string
	for i := range 20 {
		crowded = append(crowded, `{"href": "/v`+strconv.Itoa(i)+`"}`)
	}
	for _, test := range []struct {
		name, target string
		routes       map[string]reply
		want         []string
	}{
		{"A large JSON document by its first 64 KiB", a + "/description.json", map[string]reply{
			a + "/description.json": {contentType: "text/plain; charset=utf-8", body: `{"openapi": "3.0.3", "paths": {`, padding: 16 << 20},
		}, []string{a + "/description.json"}},
		{"An OpenAPI media type", a + "/spec", map[string]reply{
			a + "/spec": {contentType: "application/vnd.oai.openapi+json;version=3.1", body: `{}`},
		}, []string{a + "/spec"}},
		{"An OpenAPI media type in any case", a + "/spec", map[string]reply{
			a + "/spec": {contentType: "Application/OpenAPI+YAML; charset=utf-8", body: "title: Widgets"},
		}, []string{a + "/spec"}},
		{"A Swagger 2.0 document", a + "/swagger.yaml", map[string]reply{
			a + "/swagger.yaml": {body: "swagger: '2.0'\ninfo: {title: Widgets, version: '1'}\n"},
		}, []string{a + "/swagger.yaml"}},
		{"An OpenCollection", a + "/collection.json", map[string]reply{
			a + "/collection.json": {body: `{"info": {"name": "Widgets"}, "opencollection": "1.0.0"}`},
		}, []string{a + "/collection.json"}},
		{"Other versions and nested version fields", a + "/v2", map[string]reply{
			a + "/v2":              {body: `{"info": {"openapi": "3.1.0", "swagger": "2.0"}, "swagger": "1.2"}`},
			a + "/v2/openapi.json": {body: `{"openapi": "4.0.0"}`},
			a + "/v2/openapi.yaml": {body: "info:\n  openapi: 3.0.0\nopenapi: 2.0.0\n"},
		}, nil},
		{"Service-desc links with their titles, on any status", a + "/api", map[string]reply{
			a + "/api": {status: http.StatusUnauthorized, contentType: "application/openapi+yaml", body: yaml,
				link: `<docs/spec?view=a,b>; rel="alternate Service-Desc"; title="Widgets, API", </guide>; rel="service-doc", ` +
					`<http://api.example/spec>; rel="service-desc"`},
			a + "/docs/spec?view=a,b": {body: yaml}, a + "/guide": {body: yaml}, a + "/api/openapi.json": {body: yaml},
			"http://api.example/spec": {body: yaml},
		}, []string{a + `/docs/spec?view=a,b "Widgets, API" for ` + a + "/api"}},
		{"An API catalog, its items and the catalogs it nests", a + "/api", map[string]reply{
			a + "/.well-known/api-catalog": {contentType: "application/linkset+json", body: `{"linkset": [{"anchor": "https://api.example/api",
				"service-desc": [{"href": "/v1.json", "title": "Widgets v1"}], "service-doc": [{"href": "/guide"}],
				"api-catalog": [{"href": "/catalog/payments"}, {"href": "/.well-known/api-catalog"}], "item": [{"href": "/orders"}]}]}`},
			a + "/catalog/payments": {body: `{"linkset": [{"service-desc": [{"href": "/payments.json", "title": "Payments"}, {"href": "/v1.json"}]}]}`},
			a + "/orders":           {link: `</orders.yaml>; rel=service-desc`},
			a + "/v1.json":          {body: `{"openapi": "3.0.3"}`}, a + "/payments.json": {body: `{"openapi": "3.1.0"}`}, a + "/orders.yaml": {body: yaml},
			a + "/guide": {body: yaml},
		}, []string{
			a + `/v1.json "Widgets v1" for ` + a + "/api",
			a + `/payments.json "Payments" for ` + a + "/catalog/payments",
			a + "/orders.yaml for " + a + "/orders",
		}},
		{"The recommended entry document names under the URL", a + "/api/v1", described(a+"/api/v1/openapi.yaml", a+"/openapi.json"),
			[]string{a + "/api/v1/openapi.yaml for " + a + "/api/v1"}},
		{"One entry document under the URL", a + "/api/v1", described(a+"/api/v1/openapi.json", a+"/api/v1/openapi.yaml"),
			[]string{a + "/api/v1/openapi.json for " + a + "/api/v1"}},
		{"Eight requests", a + "/api", with(described(a+"/v0", a+"/v1", a+"/v2", a+"/v3", a+"/v4", a+"/v5", a+"/v6", a+"/v7", a+"/v8"),
			a+"/.well-known/api-catalog", reply{body: `{"linkset": [{"service-desc": [` + strings.Join(crowded, ", ") + `]}]}`}),
			[]string{a + "/v0 for " + a + "/.well-known/api-catalog", a + "/v1 for " + a + "/.well-known/api-catalog",
				a + "/v2 for " + a + "/.well-known/api-catalog", a + "/v3 for " + a + "/.well-known/api-catalog",
				a + "/v4 for " + a + "/.well-known/api-catalog", a + "/v5 for " + a + "/.well-known/api-catalog"}},
		{"After a redirect", a + "/latest", map[string]reply{
			a + "/latest":          {location: "/v2/openapi.yaml"},
			a + "/v2/openapi.yaml": {body: yaml},
		}, []string{a + "/v2/openapi.yaml"}},
		{"Past failed requests", a + "/", map[string]reply{
			a + "/":      {link: `<https://down.example/spec>; rel=service-desc, </moved>; rel=service-desc, </spec>; rel=service-desc`},
			a + "/moved": {location: "http://api.example/spec"}, "https://down.example/spec": {unreachable: true},
			a + "/spec": {body: yaml}, "http://api.example/spec": {body: yaml},
		}, []string{a + "/spec for " + a + "/"}},
		{"Not through a Linkset on an error status", a + "/", map[string]reply{
			a + "/":     {status: http.StatusNotFound, body: `{"linkset": [{"service-desc": [{"href": "/spec"}]}]}`},
			a + "/spec": {body: yaml},
		}, nil},
		{"Not through an anchored link value", a + "/", map[string]reply{
			a + "/":     {link: `</spec>; anchor="https://evil.example/"; rel=service-desc`},
			a + "/spec": {body: yaml},
		}, nil},
		{"RFC 9727 A.1", "https://www.example.com/", with(described(
			"https://developer.example.com/apis/foo_api/spec", "https://developer.example.com/apis/bar_api/spec", "https://apis.example.net/apis/cantona_api/spec"),
			"https://www.example.com/.well-known/api-catalog", fixture(t, "rfc9727-a1.json")), []string{
			"https://developer.example.com/apis/foo_api/spec for https://developer.example.com/apis/foo_api",
			"https://developer.example.com/apis/bar_api/spec for https://developer.example.com/apis/bar_api",
			"https://apis.example.net/apis/cantona_api/spec for https://apis.example.net/apis/cantona_api",
		}},
		{"RFC 9727 A.2, an item with a service-desc link", "https://www.example.com/", map[string]reply{
			"https://www.example.com/.well-known/api-catalog": fixture(t, "rfc9727-a2.json"),
			"https://developer.example.com/apis/foo_api":      {link: `</apis/foo_api/spec>; rel=service-desc`},
			"https://developer.example.com/apis/foo_api/spec": {body: yaml},
		}, []string{"https://developer.example.com/apis/foo_api/spec for https://developer.example.com/apis/foo_api"}},
		{"RFC 9727 A.4, nested catalogs", "https://www.example.com/", map[string]reply{
			"https://www.example.com/.well-known/api-catalog": fixture(t, "rfc9727-a4.json"),
			"https://ecommerce.example.com/api-catalog": {contentType: profile,
				body: `{"linkset": [{"anchor": "https://ecommerce.example.com/apis/shop", "service-desc": [{"href": "/shop.yaml", "title": "Shop"}]}]}`},
			"https://ecommerce.example.com/shop.yaml": {body: yaml},
		}, []string{`https://ecommerce.example.com/shop.yaml "Shop" for https://ecommerce.example.com/apis/shop`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, _ := offers(t, test.target, test.routes); !slices.Equal(got, test.want) {
				t.Errorf("offers = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOffersRequests(t *testing.T) {
	chain := map[string]reply{a + "/c0": {link: `</c1>; rel=api-catalog`}}
	for i := 1; i < 20; i++ {
		chain[a+"/c"+strconv.Itoa(i)] = reply{body: `{"linkset": [{"api-catalog": [{"href": "/c` + strconv.Itoa(i+1) + `"}]}]}`}
	}
	for _, test := range []struct {
		name, target string
		routes       map[string]reply
		want         []string
	}{
		{"Only the target when it is a description", a + "/openapi.yaml", map[string]reply{
			a + "/openapi.yaml": {body: yaml, link: `</other.yaml>; rel=service-desc`},
		}, []string{a + "/openapi.yaml"}},
		{"Breadth first, then the well-known catalog", a + "/", map[string]reply{
			a + "/":         {link: `</catalog>; rel=api-catalog, </one.yaml>; rel=service-desc`},
			a + "/catalog":  {body: `{"linkset": [{"service-desc": [{"href": "/two.yaml"}]}]}`},
			a + "/one.yaml": {body: yaml}, a + "/two.yaml": {body: yaml},
		}, []string{a + "/", a + "/catalog", a + "/one.yaml", a + "/.well-known/api-catalog", a + "/two.yaml"}},
		{"Entry documents last", a + "/api", nil,
			[]string{a + "/api", a + "/.well-known/api-catalog", a + "/api/openapi.json", a + "/api/openapi.yaml"}},
		{"At most 8", a + "/c0", chain,
			[]string{a + "/c0", a + "/c1", a + "/.well-known/api-catalog", a + "/c2", a + "/c3", a + "/c4", a + "/c5", a + "/c6"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, s := offers(t, test.target, test.routes); !slices.Equal(s.requests, test.want) {
				t.Errorf("requests = %q, want %q", s.requests, test.want)
			}
		})
	}
}

func TestOffersWhenTheContextEnds(t *testing.T) {
	got, s := offers(t, a+"/", map[string]reply{
		a + "/":      {link: `</spec>; rel=service-desc, </slow>; rel=service-desc, </later>; rel=service-desc`},
		a + "/spec":  {body: yaml},
		a + "/slow":  {hang: true},
		a + "/later": {body: yaml},
	})
	if want := []string{a + "/spec for " + a + "/"}; !slices.Equal(got, want) {
		t.Errorf("offers = %q, want %q", got, want)
	}
	if want := []string{a + "/", a + "/spec", a + "/slow"}; !slices.Equal(s.requests, want) {
		t.Errorf("requests = %q, want %q", s.requests, want)
	}
}

func TestGet(t *testing.T) {
	const big = 1 << 20
	s := &site{t: t, accept: accept, routes: map[string]reply{
		a + "/latest":          {location: "/v2/openapi.yaml"},
		a + "/v2/openapi.yaml": {body: yaml, padding: big},
		a + "/huge":            {padding: 32<<20 + 1},
	}}
	data, at, err := discover.Get(t.Context(), s, target(t, a+"/latest"))
	if err != nil || len(data) != len(yaml)+big || at.String() != a+"/v2/openapi.yaml" {
		t.Errorf("Get = %d bytes from %s, %v", len(data), at, err)
	}
	for _, path := range []string{"/missing", "/huge"} {
		if _, _, err := discover.Get(t.Context(), s, target(t, a+path)); err == nil {
			t.Errorf("Get(%s) succeeded", path)
		}
	}
}

func TestParseTargetRefuses(t *testing.T) {
	for _, raw := range []string{
		"http://api.example.test",
		"https://user:secret@api.example.test",
		"https://api.example.test/#top",
		"https:///v1",
		"https://api.example.test/%zz",
	} {
		if _, err := discover.ParseTarget(raw); err == nil {
			t.Errorf("ParseTarget(%q) succeeded", raw)
		}
	}
}

func TestRead(t *testing.T) {
	const limit = 32 << 20
	for _, test := range []struct {
		size int
		ok   bool
	}{
		{limit, true},
		{limit + 1, false},
	} {
		data, err := discover.Read(bytes.NewReader(make([]byte, test.size)))
		if ok := err == nil; ok != test.ok || ok && len(data) != test.size {
			t.Errorf("Read(%d bytes) = %d bytes, %v", test.size, len(data), err)
		}
	}
}
