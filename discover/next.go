package discover

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Step is one request discovery made and the rule that led to it. Status is 0 until the request is made.
type Step struct {
	URL    Target
	Via    Via
	Status int
}

// Via is the rule that led discovery to a URL.
type Via string

// The rules, each from the specification that defines it.
//
// [RFC 8631 §4.2]: https://www.rfc-editor.org/rfc/rfc8631.html#section-4.2
// [RFC 9727 §2]: https://www.rfc-editor.org/rfc/rfc9727.html#section-2
// [RFC 9727 §3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3
// [RFC 9727 §3.1]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3.1
// [RFC 9727 §4.3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-4.3
const (
	Given       Via = "given"        // the target itself
	ServiceDesc Via = "service-desc" // [RFC 8631 §4.2]
	APICatalog  Via = "api-catalog"  // [RFC 9727 §3], [RFC 9727 §4.3]
	Item        Via = "item"         // [RFC 9727 §3.1]
	WellKnown   Via = "well-known"   // [RFC 9727 §2]
)

// accept is the Accept header a step's request sends: a catalog is asked for as a linkset ([RFC 9727 §4.2]).
//
// [RFC 9727 §4.2]: https://www.rfc-editor.org/rfc/rfc9727.html#section-4.2
func (via Via) accept() string {
	if via == APICatalog || via == WellKnown {
		return linksetType
	}
	return ""
}

const linksetType = "application/linkset+json"

// ChoiceError reports a catalog that lists APIs, none of them the target. APIs are the anchors the caller can pass
// instead, sorted.
type ChoiceError struct {
	Target Target
	APIs   []*url.URL
}

func (e *ChoiceError) Error() string {
	var message strings.Builder
	fmt.Fprintf(&message, "%s publishes %d APIs; pass one of:", e.Target, len(e.APIs))
	for _, api := range e.APIs {
		fmt.Fprintf(&message, "\n  %s", api)
	}
	return message.String()
}

// resource is one response, parsed once at the boundary.
type resource struct {
	location    Target
	links       []link // from the Link header, whatever the status
	catalog     []link // from a 200 linkset body
	description []byte // nil unless the body is an OpenAPI description
}

// parse reads what discovery needs from a response. Only a 200 response has a body. A body that is not a usable
// linkset adds no links, as a malformed Link header value adds none.
func parse(r response) resource {
	base := r.url.URL()
	parsed := resource{location: r.url, links: linkHeader(base, r.header)}
	if r.status != http.StatusOK {
		return parsed
	}
	if isDescription(r.body) {
		parsed.description = r.body
	} else if mediaType, _, err := mime.ParseMediaType(r.header.Get("Content-Type")); err == nil && mediaType == linksetType {
		parsed.catalog, _ = linkset(base, r.body)
	}
	return parsed
}

// isDescription reports whether body decodes to a mapping with an openapi key, or a swagger key so that compile
// reports the version itself. It decodes as kin-openapi does: YAML, then JSON for what YAML refuses, such as
// duplicate keys.
func isDescription(body []byte) bool {
	var root map[string]any
	if yaml.Unmarshal(body, &root) != nil {
		root = nil
		if json.Unmarshal(body, &root) != nil {
			return false
		}
	}
	_, openapi := root["openapi"]
	_, swagger := root["swagger"]
	return openapi || swagger
}

// next is the whole policy, with no I/O: the requests r leads to, in order, or a *ChoiceError. r's own service-desc
// links come first, then what its catalog lists for target, then the catalogs it links to.
func next(target Target, r resource) ([]Step, error) {
	steps := follow(r.links, serviceDesc, ServiceDesc)
	listed, choice := choose(target, r.catalog)
	steps = append(steps, listed...)
	steps = append(steps, follow(r.links, apiCatalog, APICatalog)...)
	if len(steps) == 0 && choice != nil {
		return nil, choice
	}
	return steps, nil
}

// api is one API a catalog lists: an anchor with service-desc links, or an item target ([RFC 9727 §3.1]).
//
// [RFC 9727 §3.1]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3.1
type api struct {
	anchor       *url.URL
	descriptions []*url.URL
}

// choose selects target's API in catalog. The API is the one anchored at target, or the only one when target is an
// origin's root. Its service-desc links are tried in listed order; an API known only as an item is requested
// itself. With no API selected, nested catalogs are followed ([RFC 9727 §4.3]); with none, several APIs are a choice
// for the caller.
//
// [RFC 9727 §4.3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-4.3
func choose(target Target, catalog []link) ([]Step, *ChoiceError) {
	apis := listed(catalog)
	selected := slices.IndexFunc(apis, func(a api) bool { return same(a.anchor, target.URL()) })
	if path := target.url.Path; selected < 0 && (path == "" || path == "/") && len(apis) == 1 {
		selected = 0
	}
	if selected >= 0 {
		chosen := apis[selected]
		if len(chosen.descriptions) == 0 {
			return steps(Item, chosen.anchor), nil
		}
		return steps(ServiceDesc, chosen.descriptions...), nil
	}
	if nested := follow(catalog, apiCatalog, APICatalog); len(nested) > 0 || len(apis) == 0 {
		return nested, nil
	}
	choice := &ChoiceError{Target: target}
	for _, a := range apis {
		choice.APIs = append(choice.APIs, a.anchor)
	}
	slices.SortFunc(choice.APIs, func(a, b *url.URL) int { return strings.Compare(a.String(), b.String()) })
	return nil, choice
}

// listed is the APIs of catalog in order of first mention.
func listed(catalog []link) []api {
	var apis []api
	add := func(anchor *url.URL) *api {
		if i := slices.IndexFunc(apis, func(a api) bool { return same(a.anchor, anchor) }); i >= 0 {
			return &apis[i]
		}
		apis = append(apis, api{anchor: anchor})
		return &apis[len(apis)-1]
	}
	for _, l := range catalog {
		switch l.rel {
		case serviceDesc:
			a := add(l.context)
			a.descriptions = append(a.descriptions, l.target)
		case item:
			add(l.target)
		}
	}
	return apis
}

// same reports whether a and b name one API: scheme and host compare case-insensitively ([RFC 3986 §6.2.2.1]), and
// one trailing slash on the path is ignored.
//
// [RFC 3986 §6.2.2.1]: https://www.rfc-editor.org/rfc/rfc3986.html#section-6.2.2.1
func same(a, b *url.URL) bool {
	return normal(a) == normal(b)
}

func normal(u *url.URL) string {
	n := *u
	n.Scheme, n.Host = strings.ToLower(n.Scheme), strings.ToLower(n.Host)
	n.Path, n.RawPath = strings.TrimSuffix(n.Path, "/"), strings.TrimSuffix(n.RawPath, "/")
	return n.String()
}

// follow is a step for each rel target in links, in order.
func follow(links []link, rel relation, via Via) []Step {
	var targets []*url.URL
	for _, l := range links {
		if l.rel == rel {
			targets = append(targets, l.target)
		}
	}
	return steps(via, targets...)
}

// steps is a step for each of urls that is a Target; discovery requests nothing else.
func steps(via Via, urls ...*url.URL) []Step {
	var steps []Step
	for _, u := range urls {
		if httpsURL(u) {
			steps = append(steps, Step{URL: Target{*u}, Via: via})
		}
	}
	return steps
}
