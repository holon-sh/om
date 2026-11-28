package discover

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// follows reports whether discovery follows links of the relation type name: [RFC 8631 §4.2] links a service to its
// description, [RFC 9727 §3] links to an API catalog, and [RFC 9727 §3.1] lists a catalog's APIs as [RFC 6573] items.
// Registered relation types compare case-insensitively ([RFC 8288 §2.1.1]).
//
// [RFC 8631 §4.2]: https://www.rfc-editor.org/rfc/rfc8631.html#section-4.2
// [RFC 9727 §3]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3
// [RFC 9727 §3.1]: https://www.rfc-editor.org/rfc/rfc9727.html#section-3.1
// [RFC 6573]: https://www.rfc-editor.org/rfc/rfc6573.html
// [RFC 8288 §2.1.1]: https://www.rfc-editor.org/rfc/rfc8288.html#section-2.1.1
func follows(name string) bool {
	return slices.Contains([]string{"service-desc", "api-catalog", "item"}, strings.ToLower(name))
}

// link is one [RFC 8288] link that discovery follows: context to target, both absolute, with the target's title when
// it has one. A Link header and a Linkset document are two serializations of the same model, so both parse to this
// type.
//
// [RFC 8288]: https://www.rfc-editor.org/rfc/rfc8288.html#section-2
type link struct {
	context *url.URL
	target  *url.URL
	title   string
}

// linkHeader parses the Link fields of header with the permissive algorithm of [RFC 8288 Appendix B]. Each link's
// context is base, and a relative target resolves against it ([RFC 8288 §3.1]). Only the first parameter of a name
// counts ([RFC 8288 §3.3]), and the title is the title parameter ([RFC 8288 §3.4.1]). A link-value with an anchor
// parameter is dropped, since [RFC 8288 §5] says such links are not to be trusted unchecked. A header is advisory, so
// a link-value without a usable target is skipped.
//
// [RFC 8288 Appendix B]: https://www.rfc-editor.org/rfc/rfc8288.html#appendix-B
// [RFC 8288 §3.1]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3.1
// [RFC 8288 §3.3]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3.3
// [RFC 8288 §3.4.1]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3.4.1
// [RFC 8288 §5]: https://www.rfc-editor.org/rfc/rfc8288.html#section-5
func linkHeader(base *url.URL, header http.Header) []link {
	var links []link
	for _, field := range header.Values("Link") {
		for _, value := range split(field, ',') {
			if l, ok := linkValue(base, value); ok {
				links = append(links, l)
			}
		}
	}
	return links
}

// linkValue parses link-value = "<" URI-Reference ">" *( OWS ";" OWS link-param ), keeping it when one of its
// relation types is followed.
func linkValue(base *url.URL, value string) (link, bool) {
	params := split(value, ';')
	reference, open := strings.CutPrefix(strings.TrimSpace(params[0]), "<")
	reference, closed := strings.CutSuffix(reference, ">")
	target, err := base.Parse(reference)
	if !open || !closed || err != nil {
		return link{}, false
	}
	first := map[string]string{}
	for _, param := range params[1:] {
		name, value, _ := strings.Cut(param, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		if _, seen := first[name]; !seen {
			first[name] = unquote(strings.TrimSpace(value))
		}
	}
	_, anchored := first["anchor"]
	followed := slices.ContainsFunc(strings.Fields(first["rel"]), follows)
	return link{base, target, first["title"]}, followed && !anchored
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

// unquote is a parameter value with any quoted-string decoded as [RFC 8288 Appendix B.4] does.
//
// [RFC 8288 Appendix B.4]: https://www.rfc-editor.org/rfc/rfc8288.html#appendix-B.4
func unquote(s string) string {
	rest, quoted := strings.CutPrefix(s, `"`)
	if !quoted {
		return s
	}
	var value strings.Builder
	for i := 0; i < len(rest) && rest[i] != '"'; i++ {
		if rest[i] == '\\' && i+1 < len(rest) {
			i++
		}
		value.WriteByte(rest[i])
	}
	return value.String()
}

// linkset parses an application/linkset+json body per [RFC 9264 §4.2]; a document without a "linkset" array has no
// links. A missing anchor is base, and relative anchors and hrefs resolve against base. A target object's title is
// its title member ([RFC 9264 §4.2.4.2]). Members beside "linkset" are ignored as extensions ([RFC 9264 §4.2.5]).
// Go's JSON objects are unordered, so the relations of one context come in name order; contexts and the targets of
// one relation keep document order. A catalog is fetched to be followed, so any malformed link discovery follows is
// an error.
//
// [RFC 9264 §4.2]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2
// [RFC 9264 §4.2.4.2]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2.4.2
// [RFC 9264 §4.2.5]: https://www.rfc-editor.org/rfc/rfc9264.html#section-4.2.5
func linkset(base *url.URL, body []byte) ([]link, error) {
	var document struct {
		Linkset []map[string]json.RawMessage `json:"linkset"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, err
	}
	var links []link
	for _, members := range document.Linkset {
		context := base
		if anchor, ok := members["anchor"]; ok {
			var err error
			if context, err = reference(base, anchor); err != nil {
				return nil, err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(members)) {
			if !follows(name) {
				continue
			}
			var targets []struct {
				Href  json.RawMessage `json:"href"`
				Title string          `json:"title"`
			}
			if err := json.Unmarshal(members[name], &targets); err != nil {
				return nil, err
			}
			for _, target := range targets {
				href, err := reference(base, target.Href)
				if err != nil {
					return nil, err
				}
				links = append(links, link{context, href, target.Title})
			}
		}
	}
	return links, nil
}

// reference resolves the URI reference in the JSON string raw against base; a missing raw is an error.
func reference(base *url.URL, raw json.RawMessage) (*url.URL, error) {
	var reference string
	if err := json.Unmarshal(raw, &reference); err != nil {
		return nil, err
	}
	return base.Parse(reference)
}
