package discover

import (
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
)

var (
	base = &url.URL{Scheme: "https", Host: "api.example.test", Path: "/v1/widgets"}
	here = base.String()
)

// render shows links as "context rel target" so a test can compare them in order.
func render(links []link) []string {
	var rendered []string
	for _, l := range links {
		rendered = append(rendered, l.context.String()+" "+string(l.rel)+" "+l.target.String())
	}
	return rendered
}

func TestLinkHeader(t *testing.T) {
	for _, test := range []struct {
		name   string
		fields []string
		want   []string
	}{
		{"Several fields", []string{`<https://a.test/spec>; rel=service-desc`, `<https://b.test/catalog>; rel=api-catalog`},
			[]string{here + " service-desc https://a.test/spec", here + " api-catalog https://b.test/catalog"}},
		{"Several link-values", []string{`<https://a.test/spec>; rel=service-desc, <https://b.test/catalog>; rel="api-catalog"`},
			[]string{here + " service-desc https://a.test/spec", here + " api-catalog https://b.test/catalog"}},
		{"Separators inside quotes and brackets", []string{`<https://a.test/x,y;z>; title="a, b; c"; rel=service-desc`},
			[]string{here + " service-desc https://a.test/x,y;z"}},
		{"Several relation types", []string{`<https://a.test/x>; rel="item service-desc stylesheet"`},
			[]string{here + " item https://a.test/x", here + " service-desc https://a.test/x"}},
		{"Case-insensitive relation and parameter name", []string{`<https://a.test/spec>; REL=Service-Desc`},
			[]string{here + " service-desc https://a.test/spec"}},
		{"First rel counts", []string{`<https://a.test/spec>; rel=stylesheet; rel=service-desc`}, nil},
		{"Quoted-pair in value", []string{`<https://a.test/spec>; title="say \"hi\""; rel="service\-desc"`},
			[]string{here + " service-desc https://a.test/spec"}},
		{"Relative target", []string{`<openapi.yaml>; rel=service-desc`, `</catalog>; rel=api-catalog`},
			[]string{here + " service-desc https://api.example.test/v1/openapi.yaml", here + " api-catalog https://api.example.test/catalog"}},
		{"Anchor drops the link", []string{`<https://a.test/spec>; anchor="https://evil.test/"; rel=service-desc`}, nil},
		{"Unknown relation", []string{`<https://a.test/doc>; rel=service-doc`}, nil},
		{"Malformed link-values skipped", []string{`https://a.test/no-brackets; rel=service-desc, <https://a.test/open; rel=item, <https://a.test/bad>; rel=service desc, <https://a.test/ok>; rel=item`},
			[]string{here + " item https://a.test/ok"}},
		{"Unparseable target", []string{`<https://a.test/%zz>; rel=service-desc, <https://a.test/ok>; rel=item`},
			[]string{here + " item https://a.test/ok"}},
		{"Unterminated quote", []string{`<https://a.test/spec>; rel="service-desc`}, nil},
		{"No Link field", nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			header := http.Header{"Link": test.fields}
			if got := render(linkHeader(base, header)); !slices.Equal(got, test.want) {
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
		{"Absent anchor is base", `{"linkset": [{"service-desc": [{"href": "https://a.test/spec"}]}]}`,
			[]string{here + " service-desc https://a.test/spec"}},
		{"Relative anchor and href", `{"linkset": [{"anchor": "../apis/foo", "service-desc": [{"href": "foo.yaml"}]}]}`,
			[]string{"https://api.example.test/apis/foo service-desc https://api.example.test/v1/foo.yaml"}},
		{"Empty href is the linkset itself", `{"linkset": [{"api-catalog": [{"href": ""}]}]}`,
			[]string{here + " api-catalog " + here}},
		{"Order of contexts and targets", `{"linkset": [
			{"anchor": "https://b.test/", "item": [{"href": "https://b.test/2"}, {"href": "https://b.test/1"}]},
			{"anchor": "https://a.test/", "item": [{"href": "https://a.test/1"}]}]}`,
			[]string{"https://b.test/ item https://b.test/2", "https://b.test/ item https://b.test/1", "https://a.test/ item https://a.test/1"}},
		{"Unknown relations, attributes and extensions ignored", `{"linkset": [{"status": [{"type": "x"}], "https://rel.test/x": 3,
			"service-desc": [{"href": "https://a.test/spec", "type": "application/yaml", "title": "Spec"}]}], "x-extra": true}`,
			[]string{here + " service-desc https://a.test/spec"}},
		{"Case-insensitive relation", `{"linkset": [{"Service-Desc": [{"href": "https://a.test/spec"}]}]}`,
			[]string{here + " service-desc https://a.test/spec"}},
		{"Empty linkset", `{"linkset": []}`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			links, err := linkset(base, []byte(test.body))
			if err != nil {
				t.Fatal(err)
			}
			if got := render(links); !slices.Equal(got, test.want) {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestLinksetMalformed(t *testing.T) {
	for _, test := range []struct{ name, body string }{
		{"Not JSON", `linkset`},
		{"Array document", `[{"item": [{"href": "https://a.test/"}]}]`},
		{"No linkset member", `{"links": []}`},
		{"Null linkset", `{"linkset": null}`},
		{"Linkset not an array", `{"linkset": {"item": [{"href": "https://a.test/"}]}}`},
		{"Context not an object", `{"linkset": ["https://a.test/"]}`},
		{"Anchor not a string", `{"linkset": [{"anchor": 1, "item": [{"href": "https://a.test/"}]}]}`},
		{"Unparseable anchor", `{"linkset": [{"anchor": "https://a.test/%zz", "item": [{"href": "https://a.test/"}]}]}`},
		{"Targets not an array", `{"linkset": [{"item": {"href": "https://a.test/"}}]}`},
		{"Missing href", `{"linkset": [{"item": [{"type": "text/html"}]}]}`},
		{"Href not a string", `{"linkset": [{"service-desc": [{"href": 1}]}]}`},
		{"Unparseable href", `{"linkset": [{"api-catalog": [{"href": "https://a.test/%zz"}]}]}`},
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
			"https://developer.example.com/apis/foo_api service-desc https://developer.example.com/apis/foo_api/spec",
			"https://developer.example.com/apis/bar_api service-desc https://developer.example.com/apis/bar_api/spec",
			"https://apis.example.net/apis/cantona_api service-desc https://apis.example.net/apis/cantona_api/spec",
		}},
		{"rfc9727-a2.json", []string{
			catalog + " item https://developer.example.com/apis/foo_api",
			catalog + " item https://developer.example.com/apis/bar_api",
			catalog + " item https://developer.example.com/apis/cantona_api",
		}},
		{"rfc9727-a4.json", []string{
			catalog + " api-catalog https://apis.example.com/iot/api-catalog",
			catalog + " api-catalog https://ecommerce.example.com/api-catalog",
			catalog + " api-catalog https://developer.example.com/gaming/api-catalog",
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
