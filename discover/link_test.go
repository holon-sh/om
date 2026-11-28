package discover

import (
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
)

var (
	base = &url.URL{Scheme: "https", Host: "api.example.test", Path: "/v1/widgets"}
	here = base.String()
)

// render shows links as "context target" and any quoted title, so a test can compare them in order.
func render(links []link) []string {
	var rendered []string
	for _, l := range links {
		r := l.context.String() + " " + l.target.String()
		if l.title != "" {
			r += " " + strconv.Quote(l.title)
		}
		rendered = append(rendered, r)
	}
	return rendered
}

func TestLinkHeader(t *testing.T) {
	for _, test := range []struct {
		name   string
		fields []string
		want   []string
	}{
		{"Kept", []string{
			`<https://a.test/x,y;z>; title="\", b; c"; REL="item Service-Desc stylesheet", <openapi.yaml>; rel=api-catalog`,
			`<https://b.test/spec>; rel="service\-desc"; title=One; rel=other; TITLE=Two`,
		}, []string{
			here + ` https://a.test/x,y;z "\", b; c"`,
			here + " https://api.example.test/v1/openapi.yaml",
			here + ` https://b.test/spec "One"`,
		}},
		{"Dropped", []string{
			`https://a.test/no-brackets; rel=item, <https://a.test/%zz>; rel=item, <https://a.test/x>; anchor="https://evil.test/"; rel=item, <https://a.test/ok>; rel=item, <https://a.test/doc>; rel=service-doc`,
		}, []string{here + " https://a.test/ok"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := render(linkHeader(base, http.Header{"Link": test.fields})); !slices.Equal(got, test.want) {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestLinkset(t *testing.T) {
	for _, test := range []struct {
		name, body string
		want       []string
	}{
		{"Relative, absent and case-insensitive", `{"linkset": [
			{"Service-Desc": [{"href": "foo.yaml", "type": "application/yaml", "title": "Foo"}], "https://rel.test/x": 3},
			{"anchor": "../apis/foo", "api-catalog": [{"href": ""}]}], "x-extra": true}`, []string{
			here + ` https://api.example.test/v1/foo.yaml "Foo"`,
			"https://api.example.test/apis/foo " + here,
		}},
		{"No links", `{"links": []}`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			links, err := linkset(base, []byte(test.body))
			if got := render(links); err != nil || !slices.Equal(got, test.want) {
				t.Fatalf("got %q, %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestLinksetMalformed(t *testing.T) {
	for _, test := range []struct{ name, body string }{
		{"Context not an object", `{"linkset": [{}, 1]}`},
		{"Targets not an array", `{"linkset": [{"item": {}}]}`},
		{"Anchor not a string", `{"linkset": [{"anchor": 1}]}`},
		{"Unparseable anchor", `{"linkset": [{"anchor": "https://a.test/%zz"}]}`},
		{"Missing href", `{"linkset": [{"item": [{"type": "text/html"}]}]}`},
		{"Href not a string", `{"linkset": [{"item": [{"href": 1}]}]}`},
		{"Unparseable href", `{"linkset": [{"item": [{"href": "https://a.test/%zz"}]}]}`},
		{"Title not a string", `{"linkset": [{"item": [{"href": "/x", "title": 1}]}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if links, err := linkset(base, []byte(test.body)); err == nil {
				t.Fatalf("parsed a malformed linkset: %q", render(links))
			}
		})
	}
}

// TestLinksetRFC9727 parses the informative examples of [RFC 9727 Appendix A].
//
// [RFC 9727 Appendix A]: https://www.rfc-editor.org/rfc/rfc9727.html#appendix-A
func TestLinksetRFC9727(t *testing.T) {
	const catalog = "https://www.example.com/.well-known/api-catalog"
	for _, test := range []struct {
		file string
		want []string
	}{
		{"rfc9727-a1.json", []string{
			"https://developer.example.com/apis/foo_api https://developer.example.com/apis/foo_api/spec",
			"https://developer.example.com/apis/bar_api https://developer.example.com/apis/bar_api/spec",
			"https://apis.example.net/apis/cantona_api https://apis.example.net/apis/cantona_api/spec",
		}},
		{"rfc9727-a2.json", []string{
			catalog + " https://developer.example.com/apis/foo_api",
			catalog + " https://developer.example.com/apis/bar_api",
			catalog + " https://developer.example.com/apis/cantona_api",
		}},
	} {
		t.Run(test.file, func(t *testing.T) {
			body, err := os.ReadFile("testdata/" + test.file)
			if err != nil {
				t.Fatal(err)
			}
			links, err := linkset(base, body)
			if err != nil {
				t.Fatal(err)
			}
			if got := render(links); !slices.Equal(got, test.want) {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}
