package discover_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/holon-sh/om/discover"
)

// reply is a canned response. In header values and bodies, {base} is the test server's URL.
type reply struct {
	status int
	header http.Header
	body   string
}

const (
	spec       = "openapi: 3.1.0\ninfo: {title: Widgets, version: '1'}\npaths: {}\n"
	html       = "<!doctype html><title>Widgets</title>"
	profile    = `application/linkset+json; profile="https://www.rfc-editor.org/info/rfc9727"`
	linksetAcc = "application/linkset+json"
)

func page(link ...string) reply {
	return reply{status: 200, header: http.Header{"Content-Type": {"text/html"}, "Link": link}, body: html}
}

func catalog(body string) reply {
	return reply{status: 200, header: http.Header{"Content-Type": {profile}}, body: body}
}

// insecure redirects to plain HTTP, which fetch refuses.
var insecure = reply{status: 302, header: http.Header{"Location": {"http://127.0.0.1/"}}}

func description() reply {
	return reply{status: 200, header: http.Header{"Content-Type": {"application/yaml"}}, body: spec}
}

// fixture is an RFC 9727 appendix example with its example hosts moved to the test server.
func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	for _, host := range []string{"www.example.com", "developer.example.com", "apis.example.net", "apis.example.com", "ecommerce.example.com"} {
		body = strings.ReplaceAll(body, "https://"+host, "{base}")
	}
	return body
}

// find runs Find for path against a server answering routes, and returns the trail as "path status via". It checks
// that every request sent the Accept header its rule calls for.
func find(t *testing.T, path string, routes map[string]reply) (discover.Description, []string, string, error) {
	t.Helper()
	var mu sync.Mutex
	accepts := map[string]string{}
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		accepts[r.URL.RequestURI()] = strings.Join(r.Header.Values("Accept"), ",")
		mu.Unlock()
		reply, ok := routes[r.URL.RequestURI()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		for name, values := range reply.header {
			for _, value := range values {
				w.Header().Add(name, strings.ReplaceAll(value, "{base}", server.URL))
			}
		}
		w.WriteHeader(reply.status)
		w.Write([]byte(strings.ReplaceAll(reply.body, "{base}", server.URL)))
	}))
	t.Cleanup(server.Close)
	target, err := discover.ParseTarget(server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	found, err := discover.Find(t.Context(), server.Client().Transport, target)
	trail := found.Trail
	var notFound *discover.NotFoundError
	if errors.As(err, &notFound) {
		trail = notFound.Trail
	}
	var rendered []string
	for _, step := range trail {
		requested := strings.TrimPrefix(step.URL.String(), server.URL)
		outcome := strconv.Itoa(step.Status)
		if step.Err != nil {
			outcome = "failed"
		}
		rendered = append(rendered, requested+" "+outcome+" "+string(step.Via))
		want := ""
		if step.Via == discover.APICatalog || step.Via == discover.WellKnown {
			want = linksetAcc
		}
		if accepts[requested] != want {
			t.Errorf("%s sent Accept %q, want %q", requested, accepts[requested], want)
		}
	}
	return found, rendered, server.URL, err
}

func TestFind(t *testing.T) {
	for _, test := range []struct {
		name   string
		path   string
		routes map[string]reply
		trail  []string
		found  bool
	}{
		{name: "The target is a description", path: "/openapi.yaml",
			routes: map[string]reply{"/openapi.yaml": description()},
			trail:  []string{"/openapi.yaml 200 given"}, found: true},
		{name: "A Swagger 2 document is left to compile", path: "/swagger.json",
			routes: map[string]reply{"/swagger.json": {status: 200, body: `{"swagger": "2.0"}`}},
			trail:  []string{"/swagger.json 200 given"}, found: true},
		{name: "Service-desc on a 404", path: "/v1",
			routes: map[string]reply{"/v1": {status: 404, header: http.Header{"Link": {"</openapi.yaml>; rel=service-desc"}}}, "/openapi.yaml": description()},
			trail:  []string{"/v1 404 given", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Service-desc on a 401", path: "/v1",
			routes: map[string]reply{"/v1": {status: 401, header: http.Header{"Link": {"</openapi.yaml>; rel=service-desc"}}, body: spec}, "/openapi.yaml": description()},
			trail:  []string{"/v1 401 given", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Two links in one field, two relation types in one rel", path: "/v1",
			routes: map[string]reply{"/v1": page(`</gone>; rel="stylesheet service-desc", </openapi.yaml>; rel=service-desc`), "/openapi.yaml": description()},
			trail:  []string{"/v1 200 given", "/gone 404 service-desc", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "First service-desc is HTML", path: "/v1",
			routes: map[string]reply{"/v1": page("</docs>; rel=service-desc", "</openapi.yaml>; rel=service-desc"), "/docs": page(), "/openapi.yaml": description()},
			trail:  []string{"/v1 200 given", "/docs 200 service-desc", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Unreachable service-desc is passed over", path: "/v1",
			routes: map[string]reply{"/v1": page("<https://127.0.0.1:1/openapi.yaml>; rel=service-desc", "</openapi.yaml>; rel=service-desc"), "/openapi.yaml": description()},
			trail:  []string{"/v1 200 given", "https://127.0.0.1:1/openapi.yaml failed service-desc", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Failed target leads to the well-known catalog", path: "/v1",
			routes: map[string]reply{"/v1": insecure, "/.well-known/api-catalog": catalog(`{"linkset": [{"anchor": "{base}/v1", "service-desc": [{"href": "/openapi.yaml"}]}]}`), "/openapi.yaml": description()},
			trail:  []string{"/v1 failed given", "/.well-known/api-catalog 200 well-known", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Anchored link ignored", path: "/v1",
			routes: map[string]reply{"/v1": page(`</openapi.yaml>; anchor="/other"; rel=service-desc`), "/openapi.yaml": description()},
			trail:  []string{"/v1 200 given", "/.well-known/api-catalog 404 well-known"}},
		{name: "HTTP link target skipped", path: "/v1",
			routes: map[string]reply{"/v1": page("<http://127.0.0.1/openapi.yaml>; rel=service-desc")},
			trail:  []string{"/v1 200 given", "/.well-known/api-catalog 404 well-known"}},
		{name: "Header api-catalog", path: "/v1",
			routes: map[string]reply{
				"/v1":           page("</catalog>; rel=api-catalog"),
				"/catalog":      catalog(`{"linkset": [{"anchor": "{base}/v1", "service-desc": [{"href": "/openapi.yaml"}]}]}`),
				"/openapi.yaml": description(),
			},
			trail: []string{"/v1 200 given", "/catalog 200 api-catalog", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Linkset type compared case-insensitively", path: "/v1",
			routes: map[string]reply{
				"/v1":           page("</catalog>; rel=api-catalog"),
				"/catalog":      {status: 200, header: http.Header{"Content-Type": {"Application/Linkset+JSON"}}, body: `{"linkset": [{"anchor": "{base}/v1", "service-desc": [{"href": "/openapi.yaml"}]}]}`},
				"/openapi.yaml": description(),
			},
			trail: []string{"/v1 200 given", "/catalog 200 api-catalog", "/openapi.yaml 200 service-desc"}, found: true},
		{name: "Linkset body of another type is not a catalog", path: "/v1",
			routes: map[string]reply{
				"/v1":      page("</catalog>; rel=api-catalog"),
				"/catalog": {status: 200, header: http.Header{"Content-Type": {"application/json"}}, body: `{"linkset": [{"anchor": "{base}/v1", "service-desc": [{"href": "/openapi.yaml"}]}]}`},
			},
			trail: []string{"/v1 200 given", "/catalog 200 api-catalog", "/.well-known/api-catalog 404 well-known"}},
		{name: "Malformed catalog leads nowhere", path: "/v1",
			routes: map[string]reply{"/v1": page("</catalog>; rel=api-catalog"), "/catalog": catalog("{")},
			trail:  []string{"/v1 200 given", "/catalog 200 api-catalog", "/.well-known/api-catalog 404 well-known"}},
		{name: "RFC 9727 A.1 at the well-known URL", path: "/apis/foo_api",
			routes: map[string]reply{"/.well-known/api-catalog": catalog(fixture(t, "rfc9727-a1.json")), "/apis/foo_api/spec": description()},
			trail:  []string{"/apis/foo_api 404 given", "/.well-known/api-catalog 200 well-known", "/apis/foo_api/spec 200 service-desc"}, found: true},
		{name: "RFC 9727 A.2 item with a service-desc header", path: "/apis/foo_api/",
			routes: map[string]reply{
				"/.well-known/api-catalog": catalog(fixture(t, "rfc9727-a2.json")),
				"/apis/foo_api":            page("</apis/foo_api/spec>; rel=service-desc"),
				"/apis/foo_api/spec":       description(),
			},
			trail: []string{"/apis/foo_api/ 404 given", "/.well-known/api-catalog 200 well-known", "/apis/foo_api 200 item", "/apis/foo_api/spec 200 service-desc"}, found: true},
		{name: "RFC 9727 A.4 nested catalogs", path: "/apis/widgets",
			routes: map[string]reply{
				"/.well-known/api-catalog": catalog(fixture(t, "rfc9727-a4.json")),
				"/api-catalog":             catalog(`{"linkset": [{"anchor": "{base}/apis/widgets", "service-desc": [{"href": "/widgets.yaml"}]}]}`),
				"/widgets.yaml":            description(),
			},
			trail: []string{"/apis/widgets 404 given", "/.well-known/api-catalog 200 well-known", "/iot/api-catalog 404 api-catalog", "/api-catalog 200 api-catalog", "/widgets.yaml 200 service-desc"}, found: true},
		{name: "Catalogs linking each other", path: "/",
			routes: map[string]reply{
				"/":  page("</a>; rel=api-catalog"),
				"/a": catalog(`{"linkset": [{"api-catalog": [{"href": "/b"}]}]}`),
				"/b": catalog(`{"linkset": [{"api-catalog": [{"href": "/a"}]}]}`),
			},
			trail: []string{"/ 200 given", "/a 200 api-catalog", "/b 200 api-catalog", "/.well-known/api-catalog 404 well-known"}},
		{name: "At most 8 requests", path: "/c0",
			routes: chain(20),
			trail:  []string{"/c0 200 given", "/c1 200 api-catalog", "/c2 200 api-catalog", "/c3 200 api-catalog", "/c4 200 api-catalog", "/c5 200 api-catalog", "/c6 200 api-catalog", "/c7 200 api-catalog"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			found, trail, _, err := find(t, test.path, test.routes)
			if test.found && err != nil {
				t.Fatalf("Find: %v", err)
			}
			var notFound *discover.NotFoundError
			if !test.found && !errors.As(err, &notFound) {
				t.Fatalf("Find error = %v, want *NotFoundError", err)
			}
			if !slices.Equal(trail, test.trail) {
				t.Errorf("trail = %q, want %q", trail, test.trail)
			}
			if last := found.Trail; test.found && (found.Location.String() != last[len(last)-1].URL.String() || len(found.Data) == 0) {
				t.Errorf("found %d bytes at %s", len(found.Data), found.Location)
			}
		})
	}
}

// chain is catalogs /c0 -> /c1 -> ... -> /c<n>.
func chain(n int) map[string]reply {
	routes := map[string]reply{"/c0": page("</c1>; rel=api-catalog")}
	for i := 1; i < n; i++ {
		routes["/c"+strconv.Itoa(i)] = catalog(`{"linkset": [{"api-catalog": [{"href": "/c` + strconv.Itoa(i+1) + `"}]}]}`)
	}
	return routes
}

func TestFindLocationAfterRedirect(t *testing.T) {
	found, _, base, err := find(t, "/latest", map[string]reply{
		"/latest":          {status: 302, header: http.Header{"Location": {"/v2/openapi.yaml"}}},
		"/v2/openapi.yaml": description(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if found.Location.String() != base+"/v2/openapi.yaml" || len(found.Trail) != 1 {
		t.Errorf("found at %s after %d steps", found.Location, len(found.Trail))
	}
}

func TestFindChoice(t *testing.T) {
	two := `{"linkset": [
		{"anchor": "{base}/apis/orders", "service-desc": [{"href": "/orders.yaml"}]},
		{"anchor": "{base}/apis/billing", "service-desc": [{"href": "/billing.yaml"}]}]}`
	one := `{"linkset": [{"anchor": "{base}/apis/orders", "service-desc": [{"href": "/orders.yaml"}]}]}`
	for _, test := range []struct {
		path, catalog, want string
	}{
		{"/", two, "{base}/ publishes 2 APIs; pass one of:\n  {base}/apis/billing\n  {base}/apis/orders"},
		{"/v1", one, "{base}/v1 is not the API its catalog lists; pass it instead:\n  {base}/apis/orders"},
	} {
		_, _, base, err := find(t, test.path, map[string]reply{"/.well-known/api-catalog": catalog(test.catalog)})
		var choice *discover.ChoiceError
		if !errors.As(err, &choice) {
			t.Fatalf("Find(%s) error = %v, want *ChoiceError", test.path, err)
		}
		if want := strings.ReplaceAll(test.want, "{base}", base); choice.Error() != want {
			t.Errorf("Error() = %q, want %q", choice.Error(), want)
		}
	}
}

func TestFindChoiceYieldsToALaterMatch(t *testing.T) {
	two := `{"linkset": [{"anchor": "{base}/apis/orders", "service-desc": [{"href": "/orders.yaml"}]},
		{"anchor": "{base}/apis/billing", "service-desc": [{"href": "/billing.yaml"}]}]}`
	_, trail, _, err := find(t, "/apis/widgets", map[string]reply{
		"/apis/widgets": page("</a>; rel=api-catalog", "</b>; rel=api-catalog"),
		"/a":            catalog(two),
		"/b":            catalog(`{"linkset": [{"anchor": "{base}/apis/widgets", "service-desc": [{"href": "/widgets.yaml"}]}]}`),
		"/widgets.yaml": description(),
	})
	if err != nil || len(trail) != 4 {
		t.Errorf("Find = %q, %v", trail, err)
	}
}

func TestFindWellKnownFailure(t *testing.T) {
	_, trail, base, err := find(t, "/", map[string]reply{"/": page(), "/.well-known/api-catalog": insecure})
	var notFound *discover.NotFoundError
	if !errors.As(err, &notFound) || !slices.Equal(trail, []string{"/ 200 given", "/.well-known/api-catalog failed well-known"}) {
		t.Fatalf("Find = %q, %v", trail, err)
	}
	if line := base + "/.well-known/api-catalog ("; !strings.Contains(err.Error(), line) || !strings.HasSuffix(err.Error(), "invalid document redirect, well-known)") {
		t.Errorf("Error() = %q, want the failure in place of a status", err.Error())
	}
}

func TestFindCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()
	target, err := discover.ParseTarget(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = discover.Find(ctx, server.Client().Transport, target)
	if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Errorf("Find = %v after %s, want context.Canceled at once", err, time.Since(start))
	}
}

func TestNotFoundErrorMessage(t *testing.T) {
	target, err := discover.ParseTarget("https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	wellKnown, _ := discover.ParseTarget("https://example.org/.well-known/api-catalog")
	notFound := &discover.NotFoundError{Target: target, Trail: []discover.Step{
		{URL: target, Via: discover.Given, Status: 200},
		{URL: wellKnown, Via: discover.WellKnown, Status: 404},
		{URL: wellKnown, Via: discover.APICatalog, Err: errors.New("connection refused")},
	}}
	const want = "no OpenAPI description found for https://example.org; tried:\n" +
		"  https://example.org (HTTP 200, given)\n" +
		"  https://example.org/.well-known/api-catalog (HTTP 404, well-known)\n" +
		"  https://example.org/.well-known/api-catalog (connection refused, api-catalog)"
	if notFound.Error() != want {
		t.Errorf("Error() = %q", notFound.Error())
	}
}
