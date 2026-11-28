package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// relation is a link relation type om follows. Registered relation types compare case-insensitively, as
// [RFC 8288 §2.1.1] requires, so a relation is always lower case.
//
// [RFC 8288 §2.1.1]: https://www.rfc-editor.org/rfc/rfc8288.html#section-2.1.1
type relation string

// The relations om follows: [RFC 8631 §4.2] links a service to its description, [RFC 9727 §3] links to an API
// catalog, and [RFC 9727 §3.1] lists a catalog's APIs as [RFC 6573] items.
//
// [RFC 8631 §4.2]: https://www.rfc-editor.org/rfc/rfc8631.html#section-4.2
// [RFC 9727 §3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3
// [RFC 9727 §3.1]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3.1
// [RFC 6573]: https://www.rfc-editor.org/rfc/rfc6573.html
const (
	serviceDesc relation = "service-desc"
	apiCatalog  relation = "api-catalog"
	item        relation = "item"
)

// known is the relation that name spells, if om follows it.
func known(name string) (relation, bool) {
	rel := relation(strings.ToLower(name))
	return rel, slices.Contains([]relation{serviceDesc, apiCatalog, item}, rel)
}

// link is one [RFC 8288] link: context --rel--> target, both absolute. A Link header and a Linkset document are
// two serializations of the same model, so both parse to this type.
//
// [RFC 8288]: https://www.rfc-editor.org/rfc/rfc8288.html#section-2
type link struct {
	context *url.URL
	rel     relation
	target  *url.URL
}

// linkHeader parses the Link fields of header per [RFC 8288 §3]. Each link's context is base, and a relative target
// resolves against it ([RFC 8288 §3.1]). Only the first rel parameter counts ([RFC 8288 §3.3]). A link-value with an
// anchor parameter is dropped, since [RFC 8288 §5] says such links are not to be trusted unchecked. A header is
// advisory, so a malformed link-value is skipped rather than failing the others.
//
// [RFC 8288 §3]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3
// [RFC 8288 §3.1]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3.1
// [RFC 8288 §3.3]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3.3
// [RFC 8288 §5]: https://www.rfc-editor.org/rfc/rfc8288.html#section-5
func linkHeader(base *url.URL, header http.Header) []link {
	var links []link
	for _, field := range header.Values("Link") {
		for _, value := range split(field, ',') {
			links = append(links, linkValue(base, value)...)
		}
	}
	return links
}

// linkValue parses link-value = "<" URI-Reference ">" *( OWS ";" OWS link-param ).
func linkValue(base *url.URL, value string) []link {
	params := split(value, ';')
	reference, ok := strings.CutPrefix(trim(params[0]), "<")
	reference, closed := strings.CutSuffix(reference, ">")
	target, err := url.Parse(reference)
	if !ok || !closed || err != nil {
		return nil
	}
	target = base.ResolveReference(target)
	var first *string
	for _, param := range params[1:] {
		name, raw, _ := strings.Cut(param, "=")
		switch strings.ToLower(trim(name)) {
		case "anchor":
			return nil
		case "rel":
			if first == nil {
				first = &raw
			}
		}
	}
	if first == nil {
		return nil
	}
	rels, ok := unquote(trim(*first))
	if !ok {
		return nil
	}
	var links []link
	for _, name := range strings.Fields(rels) {
		if rel, ok := known(name); ok {
			links = append(links, link{base, rel, target})
		}
	}
	return links
}

// split cuts s at each sep outside a quoted-string and outside <...>.
func split(s string, sep byte) []string {
	var parts []string
	quoted, bracketed, start := false, false, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quoted && c == '\\':
			i++
		case quoted:
			quoted = c != '"'
		case bracketed:
			bracketed = c != '>'
		case c == '"':
			quoted = true
		case c == '<':
			bracketed = true
		case c == sep:
			parts, start = append(parts, s[start:i]), i+1
		}
	}
	return append(parts, s[start:])
}

func trim(s string) string { return strings.Trim(s, " \t") }

var token = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// unquote is the value of a parameter, a token or a quoted-string with quoted-pairs ([RFC 9110 §5.6]).
//
// [RFC 9110 §5.6]: https://www.rfc-editor.org/rfc/rfc9110.html#section-5.6
func unquote(s string) (string, bool) {
	if token.MatchString(s) {
		return s, true
	}
	inner, open := strings.CutPrefix(s, `"`)
	inner, closed := strings.CutSuffix(inner, `"`)
	if !open || !closed {
		return "", false
	}
	var value strings.Builder
	for i := 0; i < len(inner); i++ {
		switch c := inner[i]; {
		case c == '"' || c == '\\' && i == len(inner)-1:
			return "", false
		case c == '\\':
			i++
		}
		value.WriteByte(inner[i])
	}
	return value.String(), true
}

// linkset parses an application/linkset+json body per [RFC 9264 §4.2]. A missing anchor is base, and relative anchors
// and hrefs resolve against base. Members beside "linkset" are ignored as extensions ([RFC 9264 §4.2.5]). Go's JSON
// objects are unordered, so the relations of one context come in name order; contexts and the targets of one
// relation keep document order. A known relation whose target has no usable href makes the catalog malformed.
//
// [RFC 9264 §4.2]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2
// [RFC 9264 §4.2.5]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2.5
func linkset(base *url.URL, body []byte) ([]link, error) {
	var document struct {
		Linkset []map[string]json.RawMessage `json:"linkset"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("linkset: %w", err)
	}
	if document.Linkset == nil {
		return nil, errors.New(`linkset: no "linkset" array`)
	}
	var links []link
	for _, members := range document.Linkset {
		context, err := anchor(base, members["anchor"])
		if err != nil {
			return nil, fmt.Errorf("linkset: anchor: %w", err)
		}
		for _, name := range slices.Sorted(maps.Keys(members)) {
			rel, ok := known(name)
			if !ok {
				continue
			}
			var targets []struct {
				Href *string `json:"href"`
			}
			if err := json.Unmarshal(members[name], &targets); err != nil {
				return nil, fmt.Errorf("linkset: %s: %w", name, err)
			}
			for _, target := range targets {
				if target.Href == nil {
					return nil, fmt.Errorf("linkset: %s target has no href", name)
				}
				href, err := url.Parse(*target.Href)
				if err != nil {
					return nil, fmt.Errorf("linkset: %s: %w", name, err)
				}
				links = append(links, link{context, rel, base.ResolveReference(href)})
			}
		}
	}
	return links, nil
}

// anchor is the context of a link context object ([RFC 9264 §4.2.2]).
//
// [RFC 9264 §4.2.2]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2.2
func anchor(base *url.URL, raw json.RawMessage) (*url.URL, error) {
	if raw == nil {
		return base, nil
	}
	var reference string
	if err := json.Unmarshal(raw, &reference); err != nil {
		return nil, err
	}
	context, err := url.Parse(reference)
	if err != nil {
		return nil, err
	}
	return base.ResolveReference(context), nil
}
