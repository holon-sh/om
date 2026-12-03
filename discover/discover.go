// Package discover finds the OpenAPI descriptions an API publishes, from an HTTPS URL.
package discover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"

	"github.com/holon-sh/om/internal/core"
)

// Target is an HTTPS URL without credentials or a fragment. It is the only
// kind of URL discovery requests, so the rule is checked once, here.
type Target struct{ url url.URL }

// ParseTarget parses raw as a Target.
func ParseTarget(raw string) (Target, error) {
	u, err := url.Parse(raw)
	if err != nil || !httpsURL(u) {
		return Target{}, errors.New("document URL must be HTTPS without credentials or a fragment")
	}
	return Target{*u}, nil
}

// URL returns a copy of the target's URL.
func (t Target) URL() *url.URL { return &t.url }

func (t Target) String() string { return t.url.String() }

func httpsURL(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

// Read reads one document, refusing more than 32 MiB.
func Read(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, core.DocumentLimit+1))
	if len(data) > core.DocumentLimit {
		return nil, fmt.Errorf("OpenAPI document exceeds %d MiB", core.DocumentLimit>>20)
	}
	return data, err
}

// Get reads the document at target in full, through Read, and returns it with the URL it was served from. It asks for
// the representation Offers judged.
func Get(ctx context.Context, transport http.RoundTripper, target Target) ([]byte, Target, error) {
	r, err := fetch(ctx, transport, target, Read)
	if err == nil && r.status != http.StatusOK {
		err = fmt.Errorf("%s answered HTTP %d", r.url, r.status)
	}
	return r.body, r.url, err
}

// response is a fetched response. Only a 200 response's body is read.
type response struct {
	url    Target // after redirects
	status int
	header http.Header
	body   []byte
}

// fetch performs one GET of target through transport, following at most 10 redirects, each to a URL that is itself
// a valid Target, and sending accept. A status other than 200 is not an error, and its body is not read; a 200 body
// is read by read.
func fetch(ctx context.Context, transport http.RoundTripper, target Target, read func(io.Reader) ([]byte, error)) (response, error) {
	req := (&http.Request{Method: http.MethodGet, URL: target.URL(), Header: http.Header{"Accept": {accept}}}).WithContext(ctx)
	core.SetUserAgent(req.Header)
	client := http.Client{
		Transport: transport,
		Timeout:   core.DocumentTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !httpsURL(req.URL) {
				return errors.New("invalid document redirect")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return response{url: target}, err
	}
	defer resp.Body.Close()
	// CheckRedirect has held every redirect to the Target rule.
	fetched := response{url: Target{*resp.Request.URL}, status: resp.StatusCode, header: resp.Header}
	if fetched.status == http.StatusOK {
		fetched.body, err = read(resp.Body)
	}
	return fetched, err
}

// Offer is one OpenAPI description an API publishes.
type Offer struct {
	URL   Target   // where the description is, after redirects
	Title string   // the title of the link to it, when it has one
	API   *url.URL // the context of the link to it, the API it describes; nil when it is the target itself
}

// Offers requests target and what it links to, and returns each OpenAPI description found, in the order found.
//
// When target is itself a description, that is the only offer. Otherwise Offers follows, breadth first and in listed
// order, every service-desc ([RFC 8631 §4.2]), api-catalog ([RFC 9727 §3]) and item ([RFC 9727 §3.1]) link in the Link
// header of each response and in the body of each 200 response that is a Linkset ([RFC 9264 §4.2]), starting with
// target's own and then its host's well-known API catalog ([RFC 9727 §2]). A response that is a description is an
// offer; one that is not is searched for more links, so a catalog's api-catalog links nest catalogs ([RFC 9727 §4.3]).
// When nothing is found, it tries openapi.json, then openapi.yaml, under target, the entry document names [OAS §4.3]
// recommends, and the first that is a description is the only offer.
//
// A response is a description when its status is 200 and either its media type is an OpenAPI one
// ([REST API Media Types §2.1]) or its first 64 KiB start an [OpenAPI Object] with a 3.x version or a
// [Swagger Object]; no more of a response is read. Offers makes at most 8 requests, none of them twice. A failed
// request is skipped, so the offers are what was found before ctx ended.
//
// [RFC 8631 §4.2]: https://www.rfc-editor.org/rfc/rfc8631.html#section-4.2
// [RFC 9727 §3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3
// [RFC 9727 §3.1]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3.1
// [RFC 9264 §4.2]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2
// [RFC 9727 §2]: https://www.rfc-editor.org/rfc/rfc9727.html#section-2
// [RFC 9727 §4.3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-4.3
// [OAS §4.3]: https://spec.openapis.org/oas/v3.1.1.html#openapi-description-structure
// [REST API Media Types §2.1]: https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-rest-api-mediatypes-09#section-2.1
// [OpenAPI Object]: https://spec.openapis.org/oas/v3.1.1.html#openapi-object
// [Swagger Object]: https://spec.openapis.org/oas/v2.0.html#swagger-object
func Offers(ctx context.Context, transport http.RoundTripper, target Target) []Offer {
	c := crawl{ctx: ctx, transport: transport, requested: map[string]bool{}}
	given, ok := c.sniff(target.URL())
	if ok && given.describes() {
		return []Offer{{URL: given.url}}
	}
	wellKnown := &url.URL{Scheme: "https", Host: target.url.Host, Path: "/.well-known/api-catalog"}
	queue := append(given.links(), link{context: target.URL(), target: wellKnown})
	var offers []Offer
	for ; len(queue) > 0; queue = queue[1:] {
		next := queue[0]
		r, ok := c.sniff(next.target)
		switch {
		case !ok:
		case r.describes():
			offers = append(offers, Offer{URL: r.url, Title: next.title, API: next.context})
		default:
			queue = append(queue, r.links()...)
		}
	}
	if len(offers) > 0 {
		return offers
	}
	for _, name := range []string{"openapi.json", "openapi.yaml"} {
		if r, ok := c.sniff(target.URL().JoinPath(name)); ok && r.describes() {
			return []Offer{{URL: r.url, API: target.URL()}}
		}
	}
	return nil
}

// budget is how many requests one call of Offers makes at most.
const budget = 8

// crawl is the state of one call of Offers: what it has requested, and so how much of its budget is left.
type crawl struct {
	ctx       context.Context
	transport http.RoundTripper
	requested map[string]bool
}

// accept, the Accept header of every request, asks for an OpenAPI document in one of the [REST API Media Types §2.1]
// or for the [RFC 9727 §4.2] linkset of an API catalog, before anything else.
//
// [REST API Media Types §2.1]: https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-rest-api-mediatypes-09#section-2.1
// [RFC 9727 §4.2]: https://www.rfc-editor.org/rfc/rfc9727.html#section-4.2
const accept = "application/openapi+json, application/openapi+yaml, application/linkset+json, */*;q=0.1"

// sniff requests u and reads at most 64 KiB of its body. It requests nothing, and reports false, when u is not a
// Target, was requested before, or the budget is spent or ctx has ended; it reports false too when the request fails.
func (c *crawl) sniff(u *url.URL) (response, bool) {
	key := u.String()
	if !httpsURL(u) || c.requested[key] || len(c.requested) >= budget || c.ctx.Err() != nil {
		return response{}, false
	}
	c.requested[key] = true
	r, err := fetch(c.ctx, c.transport, Target{*u}, func(body io.Reader) ([]byte, error) {
		return io.ReadAll(io.LimitReader(body, 64<<10))
	})
	return r, err == nil
}

// openAPIMediaTypes are the [REST API Media Types §2.1] of OpenAPI documents and their deprecated aliases.
//
// [REST API Media Types §2.1]: https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-rest-api-mediatypes-09#section-2.1
var openAPIMediaTypes = []string{
	"application/openapi+json", "application/openapi+yaml", "application/vnd.oai.openapi+json", "application/vnd.oai.openapi",
}

// openAPIStart matches a JSON or YAML document whose first member is the openapi field of an [OpenAPI Object] with a
// 3.x version, or the swagger field of a [Swagger Object], the string "2.0".
//
// [OpenAPI Object]: https://spec.openapis.org/oas/v3.1.1.html#openapi-object
// [Swagger Object]: https://spec.openapis.org/oas/v2.0.html#swagger-object
var openAPIStart = regexp.MustCompile(
	`\A(?:\s|#.*\n|---)*\{?\s*["']?(?:openapi["']?\s*:\s*["']?3\.|swagger["']?\s*:\s*["']2\.0["'])`)

// describes reports whether r is an OpenAPI description, judged by its media type and the start of its body alone.
func (r response) describes() bool {
	mediaType, _, _ := mime.ParseMediaType(r.header.Get("Content-Type"))
	return r.status == http.StatusOK && (slices.Contains(openAPIMediaTypes, mediaType) || openAPIStart.Match(r.body))
}

// links is what r links to: its Link header's links, whatever its status, then those of its body when that is a
// Linkset, whatever its media type.
func (r response) links() []link {
	return append(linkHeader(r.url.URL(), r.header), linkset(r.url.URL(), r.body)...)
}
