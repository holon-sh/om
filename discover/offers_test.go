package discover_test

import (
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
	link        string // Link fields, one per line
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
	if got := r.Header.Values("Accept"); !slices.Equal(got, []string{accept}) {
		s.t.Errorf("%s sent Accept %q, want %q", u, got, accept)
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
	header := http.Header{"Content-Type": {route.contentType}, "Link": strings.Split(route.link, "\n"), "Location": {route.location}}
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
	s := &site{t: t, routes: routes, cancel: cancel}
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

// TestOffers covers description sniffing, Link headers, API catalogs (including the informative example of
// [RFC 9727 Appendix A] with several APIs), redirects, the budget, and fallback entry documents.
//
// [RFC 9727 Appendix A]: https://www.rfc-editor.org/rfc/rfc9727.html#appendix-A
func TestOffers(t *testing.T) {
	several, err := os.ReadFile("testdata/rfc9727-a1.json")
	if err != nil {
		t.Fatal(err)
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
				link: `</guide>; rel="service-doc", <http://api.example/spec>; rel="service-desc", /bare; rel=item, </%zz>; rel=item, ` +
					`<docs/spec?view=a,b;c>; title="\", b; c"; REL="alternate Service-Desc stylesheet"` + "\n" +
					`<https://docs.example/two?view=a,b>; rel="service\-desc"; title=One; rel=other; TITLE=Two`},
			a + "/docs/spec?view=a,b;c": {body: yaml}, "https://docs.example/two?view=a,b": {body: yaml}, a + "/guide": {body: yaml}, a + "/bare": {body: yaml},
			a + "/api/openapi.json": {body: yaml}, "http://api.example/spec": {body: yaml},
		}, []string{a + `/docs/spec?view=a,b;c "\", b; c" for ` + a + "/api", `https://docs.example/two?view=a,b "One" for ` + a + "/api"}},
		{"An API catalog, its items and the catalogs it nests", a + "/api", map[string]reply{
			a + "/.well-known/api-catalog": {contentType: "application/linkset+json", body: `{"x-extra": true, "linkset": [{"anchor": "../api",
				"https://rel.test/x": 3, "Service-Desc": [{"href": "v1.json", "title": "Widgets v1"}], "service-doc": [{"href": "/guide"}],
				"api-catalog": [{"href": "https://pay.example/catalog"}, {"href": ""}], "item": [{"href": "https://shop.example/v2/orders"}]}]}`},
			"https://pay.example/catalog":    {body: `{"linkset": [{"service-desc": [{"href": "/payments.json", "title": "Payments"}, {"href": "https://api.example/.well-known/v1.json"}, {"href": "/refunds.json"}]}]}`},
			"https://shop.example/v2/orders": {link: `<orders.yaml>; rel=service-desc`},
			a + "/.well-known/v1.json":       {body: `{"openapi": "3.0.3"}`}, "https://pay.example/payments.json": {body: `{"openapi": "3.1.0"}`}, "https://shop.example/v2/orders.yaml": {body: yaml},
			"https://pay.example/refunds.json": {body: yaml}, a + "/guide": {body: yaml},
		}, []string{
			a + `/.well-known/v1.json "Widgets v1" for ` + a + "/api",
			`https://pay.example/payments.json "Payments" for https://pay.example/catalog`,
			"https://pay.example/refunds.json for https://pay.example/catalog",
			"https://shop.example/v2/orders.yaml for https://shop.example/v2/orders",
		}},
		{"The recommended entry document names under the URL", a + "/api/v1", map[string]reply{
			a + "/api/v1/openapi.yaml": {body: yaml}, a + "/openapi.json": {body: yaml},
		}, []string{a + "/api/v1/openapi.yaml for " + a + "/api/v1"}},
		{"One entry document under the URL", a + "/api/v1", map[string]reply{
			a + "/api/v1/openapi.json": {body: yaml}, a + "/api/v1/openapi.yaml": {body: yaml},
		}, []string{a + "/api/v1/openapi.json for " + a + "/api/v1"}},
		{"What was found before the budget was spent", a + "/", map[string]reply{
			a + "/":     {link: `</spec>; rel=item, </1>; rel=item, </2>; rel=item, </3>; rel=item, </4>; rel=item, </5>; rel=item, </6>; rel=item, </7>; rel=item`},
			a + "/spec": {body: yaml},
		}, []string{a + "/spec for " + a + "/"}},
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
			a + "/":     {link: `</spec>; anchor="https://evil.example/"; rel=service-desc, </own>; rel=service-desc`},
			a + "/spec": {body: yaml}, a + "/own": {body: yaml},
		}, []string{a + "/own for " + a + "/"}},
		{"RFC 9727 A.1", "https://www.example.com/", map[string]reply{
			"https://www.example.com/.well-known/api-catalog": {contentType: profile, body: string(several)},
			"https://developer.example.com/apis/foo_api/spec": {body: yaml},
			"https://developer.example.com/apis/bar_api/spec": {body: yaml},
			"https://apis.example.net/apis/cantona_api/spec":  {body: yaml},
		}, []string{
			"https://developer.example.com/apis/foo_api/spec for https://developer.example.com/apis/foo_api",
			"https://developer.example.com/apis/bar_api/spec for https://developer.example.com/apis/bar_api",
			"https://apis.example.net/apis/cantona_api/spec for https://apis.example.net/apis/cantona_api",
		}},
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

// TestOffersMalformedLinkset follows no link of a Linkset that has a malformed part after a good link.
func TestOffersMalformedLinkset(t *testing.T) {
	for _, malformed := range []string{
		`1`,
		`{"item": {}}`,
		`{"anchor": 1}`,
		`{"anchor": "https://a.test/%zz"}`,
		`{"item": [{"type": "text/html"}]}`,
		`{"item": [{"href": 1}]}`,
		`{"item": [{"href": "https://a.test/%zz"}]}`,
		`{"item": [{"href": "/x", "title": 1}]}`,
	} {
		if got, _ := offers(t, a+"/", map[string]reply{
			a + "/":     {body: `{"linkset": [{"item": [{"href": "/spec"}]}, ` + malformed + `]}`},
			a + "/spec": {body: yaml},
		}); got != nil {
			t.Errorf("offers = %q beside %s", got, malformed)
		}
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
	const limit = 32 << 20
	s := &site{t: t, routes: map[string]reply{
		a + "/latest":          {location: "/v2/openapi.yaml"},
		a + "/v2/openapi.yaml": {body: yaml, padding: limit - len(yaml)},
		a + "/huge":            {padding: limit + 1},
	}}
	data, at, err := discover.Get(t.Context(), s, target(t, a+"/latest"))
	if err != nil || len(data) != limit || at.String() != a+"/v2/openapi.yaml" {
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
