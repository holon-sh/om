// Package rest is om's HTTP wire runtime: it encodes and serves HTTP operations and SSE event streams, with parameters
// serialized in the styles OpenAPI defines, and enforces the invariants every HTTP frontend (OpenAPI, Swagger,
// OpenCollection) shares.
package rest

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Format is the version of the HTTP model this package writes and serves (stored under the protocol key "openapi").
// Raise it when a model of the current format can no longer be served the way this package would serve it, including
// when core's shared encoding of tools, inputs, credentials or definitions changes; every stored HTTP model then needs
// compiling again, and no other protocol's model is affected.
const Format = 4

const Oldest = 2

// Written is the oldest format that holds catalog: 4 when an argument that carries a parameter is not named after it, 3
// when an operation or event type names a server of its own, and 2 otherwise.
func Written(catalog *core.Catalog) int {
	var parameters []Parameter
	for _, o := range catalog.Operations {
		parameters = append(parameters, o.(Operation).Parameters...)
	}
	for _, s := range catalog.Events {
		parameters = append(parameters, s.(Subscription).Parameters...)
	}
	switch {
	case slices.ContainsFunc(parameters, func(p Parameter) bool { return p.Argument != "" }):
		return 4
	case len(Servers(catalog)) != 0:
		return 3
	}
	return Oldest
}

func Servers(catalog *core.Catalog) []string {
	var servers []string
	for _, o := range catalog.Operations {
		if o := o.(Operation); o.Server != "" {
			servers = append(servers, o.Server)
		}
	}
	for _, s := range catalog.Events {
		if s := s.(Subscription); s.Server != "" {
			servers = append(servers, s.Server)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(servers)))
}

// Operation is one HTTP operation: the tool it is listed as and the HTTP request it sends.
type Operation struct {
	core.Tool
	Server     string        `json:"server,omitempty"`
	Method     string        `json:"method"`
	Path       string        `json:"path"`
	Parameters []Parameter   `json:"parameters,omitempty"`
	Body       bool          `json:"body,omitempty"`
	Security   core.Security `json:"security,omitempty"`
	// Text are the concrete text media types a 2xx answer may be of in place of JSON, as a string its output schema
	// allows.
	Text []Location `json:"text,omitempty"`
}

type Parameter struct {
	Name string `json:"name"`
	// Argument is the tool argument that carries the parameter, when it is not Name.
	Argument string `json:"argument,omitempty"`
	Style
	// Fields are the properties of a Form or Multipart form whose Encoding Object gives a style, as a query
	// parameter's, or a content type, and the raw binary properties of a Multipart form, each in its part's media type.
	// Any other property is sent as the [default content type] of its value.
	//
	// [default content type]: https://spec.openapis.org/oas/v3.2.0.html#encoding-content-type
	Fields map[string]Style `json:"fields,omitempty"`
}

// Style is how a value is serialized.
type Style struct {
	In      Location `json:"in"`
	Explode bool     `json:"explode,omitempty"`
}

// Location is where an argument is sent, serialized in the style OpenAPI defines for it there:
// simple in a path or header, form in a query or cookie, and deepObject for a query object.
// https://spec.openapis.org/oas/v3.2.0.html#style-values
//
// Form is an argument whose properties are the pairs of the request body, Multipart one whose properties are its parts,
// and JSON and Text are a pair whose value is of that content type.
// https://spec.openapis.org/oas/v3.2.0.html#encoding-the-x-www-form-urlencoded-media-type
// As a parameter's location, any other media type, Text among them, is an argument that is the whole request body.
type Location string

const (
	Path       Location = "path"
	Header     Location = "header"
	Query      Location = "query"
	DeepObject Location = "deepObject"
	Cookie     Location = "cookie"
	Form       Location = "application/x-www-form-urlencoded"
	JSON       Location = "application/json"
	Text       Location = "text/plain"
	Multipart  Location = "multipart/form-data"
)

// Concrete reports whether in is one media type, without parameters, rather than a range such as text/*:
// https://www.rfc-editor.org/rfc/rfc9110.html#section-8.3.1
func Concrete(in Location) bool {
	media, parameters, err := mime.ParseMediaType(string(in))
	return err == nil && media == string(in) && len(parameters) == 0 && strings.Contains(media, "/") && !strings.Contains(media, "*")
}

// IsJSON reports whether in is application/json or a concrete media type with the +json structured syntax suffix:
// https://www.rfc-editor.org/rfc/rfc6839.html#section-3.1
func IsJSON(in Location) bool {
	return in == JSON || Concrete(in) && strings.HasSuffix(string(in), "+json") && !strings.Contains(string(in), "/+json")
}

func Textual(in Location) bool {
	return strings.HasPrefix(string(in), "text/")
}

// payload is value as a body of media type in, and the Content-Type it is sent with: a [text] type's value is its text,
// in the [charset] UTF-8, JSON's is its JSON, and any other type's value is the bytes it carries as [base64].
//
// [text]: https://www.rfc-editor.org/rfc/rfc6838.html#section-4.2.1
// [charset]: https://www.rfc-editor.org/rfc/rfc2046.html#section-4.1.2
// [base64]: https://www.rfc-editor.org/rfc/rfc4648.html#section-4
func (in Location) payload(value any) ([]byte, string, error) {
	if IsJSON(in) {
		data, err := json.Marshal(value)
		return data, string(in), err
	}
	if Textual(in) {
		text, err := scalar(value)
		return []byte(text), mime.FormatMediaType(string(in), map[string]string{"charset": "utf-8"}), err
	}
	encoded, _ := value.(string)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, "", core.Refusal(fmt.Sprintf("The %s value is not base64.", in))
	}
	return data, string(in), nil
}

// Decode reads the operations of a model whose format is Format. An operation this package cannot send, such as one
// with a missing or unknown parameter location, an unknown credential, a method not every host sends, or a path that
// does not begin with "/", fails the whole model.
func Decode(data json.RawMessage) ([]core.Operation, error) {
	var operations []Operation
	if err := json.Unmarshal(data, &operations); err != nil {
		return nil, err
	}
	decoded := make([]core.Operation, len(operations))
	for i, o := range operations {
		if err := sendable(o.Name, o.Path, o.Parameters); err != nil {
			return nil, err
		}
		if !core.SendableMethod(o.Method) {
			return nil, fmt.Errorf("operation %s: HTTP method %q is unsupported", o.Name, o.Method)
		}
		decoded[i] = o
	}
	return decoded, nil
}

func sendable(name, path string, parameters []Parameter) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("operation %s: path %q does not begin with \"/\"", name, path)
	}
	for _, p := range parameters {
		if !slices.Contains([]Location{Path, Header, Query, DeepObject, Cookie, Form}, p.In) && !Concrete(p.In) {
			return fmt.Errorf("operation %s: parameter %q has unknown location %q", name, p.Name, p.In)
		}
		for field, style := range p.Fields {
			if !slices.Contains([]Location{Query, DeepObject, JSON, Text}, style.In) && (p.In != Multipart || !Concrete(style.In)) {
				return fmt.Errorf("operation %s: field %q has unknown location %q", name, field, style.In)
			}
		}
	}
	return nil
}

// Subscription is an HTTP GET whose answer is a server-sent event stream. A client reopens a subscription whenever its
// connection drops, so opening one must be [safe]. Each event delivers the object OpenAPI 3.2 makes of a
// [server-sent event].
//
// [safe]: https://www.rfc-editor.org/rfc/rfc9110.html#section-9.2.1
// [server-sent event]: https://spec.openapis.org/oas/v3.2.0.html#special-considerations-for-server-sent-events
type Subscription struct {
	core.EventType
	Server     string        `json:"server,omitempty"`
	Path       string        `json:"path"`
	Parameters []Parameter   `json:"parameters,omitempty"`
	Security   core.Security `json:"security,omitempty"`
}

func DecodeEvents(data json.RawMessage) ([]core.Subscription, error) {
	var subscriptions []Subscription
	if err := json.Unmarshal(data, &subscriptions); err != nil {
		return nil, err
	}
	decoded := make([]core.Subscription, len(subscriptions))
	for i, s := range subscriptions {
		if err := sendable(s.Name, s.Path, s.Parameters); err != nil {
			return nil, err
		}
		decoded[i] = s
	}
	return decoded, nil
}

func (s Subscription) Request(arguments json.RawMessage) (core.Request, error) {
	return Operation{Server: s.Server, Method: http.MethodGet, Path: s.Path, Parameters: s.Parameters, Security: s.Security}.Request(arguments)
}

func (s Subscription) Replays() bool { return true }

func (s Subscription) Occurrence(item core.Item) (json.RawMessage, error) {
	return json.Marshal(struct {
		Data  string `json:"data"`
		Event string `json:"event,omitempty"`
		ID    string `json:"id,omitempty"`
	}{item.Data, item.Type, item.ID})
}

// Annotations follow the Safe and Idempotent columns of the [HTTP Method Registry].
//
// [HTTP Method Registry]: https://www.iana.org/assignments/http-methods
func (o Operation) Annotations() *mcp.ToolAnnotations {
	switch o.Method {
	case "GET", "HEAD", "OPTIONS", "PRI", "PROPFIND", "QUERY", "REPORT", "SEARCH", "TRACE":
		return &mcp.ToolAnnotations{ReadOnlyHint: true}
	case "ACL", "BASELINE-CONTROL", "BIND", "CHECKIN", "CHECKOUT", "COPY", "DELETE", "LABEL", "LINK", "MERGE",
		"MKACTIVITY", "MKCALENDAR", "MKCOL", "MKREDIRECTREF", "MKWORKSPACE", "MOVE", "ORDERPATCH", "PROPPATCH", "PUT",
		"REBIND", "UNBIND", "UNCHECKOUT", "UNLINK", "UNLOCK", "UPDATE", "UPDATEREDIRECTREF", "VERSION-CONTROL":
		return &mcp.ToolAnnotations{IdempotentHint: true}
	}
	return nil
}

var dotSegment = regexp.MustCompile(`(?i)^(?:\.|%2e){1,2}$`)

// Request serializes each parameter in its location's style, substitutes the path, and sends the body argument's raw
// bytes as the JSON body, its properties as the form body, its text as a text body, or its decoded bytes as a binary
// body, so numbers keep their precision.
func (o Operation) Request(arguments json.RawMessage) (core.Request, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &fields); err != nil {
		return core.Request{}, err
	}
	paths := map[string]string{}
	r := core.Request{Server: o.Server, Method: o.Method, Header: http.Header{}, Security: o.Security}
	if o.OutputSchema != nil {
		r.Header.Set("Accept", "application/json, */*;q=0.1")
	}
	for _, parameter := range o.Parameters {
		field, given := fields[cmp.Or(parameter.Argument, parameter.Name)]
		if !given {
			continue
		}
		if IsJSON(parameter.In) {
			r.Body = field
			r.Header.Set("Content-Type", string(parameter.In))
			continue
		}
		value, err := schema.Unmarshal(field)
		if err != nil {
			return core.Request{}, err
		}
		var part argument
		switch parameter.In {
		case Path:
			if part, err = argumentOf(value, scalar, core.Encode); !part.undefined() {
				paths[parameter.Name] = part.simple(parameter.Explode)
			}
		case Header:
			if part, err = argumentOf(value, scalar, verbatim); !part.undefined() {
				r.Header.Set(parameter.Name, part.simple(parameter.Explode))
			}
		case Cookie:
			r.Cookies, err = parameter.pairs(r.Cookies, parameter.Name, value, core.Encode)
		case Query, DeepObject:
			r.Query, err = parameter.pairs(r.Query, parameter.Name, value, core.Encode)
		default:
			if value != nil {
				var contentType string
				r.Body, contentType, err = parameter.body(value)
				r.Header.Set("Content-Type", contentType)
			}
		}
		if err != nil {
			return core.Request{}, err
		}
	}
	var missing error
	r.Path = Placeholder.ReplaceAllStringFunc(o.Path, func(field string) string {
		name := strings.Trim(field, "{}")
		value, ok := paths[name]
		if !ok && missing == nil {
			missing = core.Refusal(fmt.Sprintf("Path parameter %s must specify a value.", name))
		}
		return value
	})
	if missing != nil {
		return core.Request{}, missing
	}
	if slices.ContainsFunc(strings.Split(r.Path, "/"), dotSegment.MatchString) {
		return core.Request{}, core.Refusal("The request path contains a dot segment.")
	}
	if body, given := fields["body"]; given && o.Body {
		r.Header.Set("Content-Type", string(JSON))
		r.Body = body
	}
	return r, nil
}

// Result treats any 2xx as success. The whole body is the text, and, when the operation has an output schema, the
// structured result: null when the body is empty, the body as a string when the response is of one of its Text media
// types, and else the body parsed as JSON. A server may answer in another media type than the Accept header asks for:
// https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.1
func (o Operation) Result(response core.Response) (core.Outcome, error) {
	if response.Status/100 != 2 {
		return core.Outcome{}, response.Refusal()
	}
	outcome := core.Outcome{Text: response.Body}
	if o.OutputSchema != nil {
		text, err := response.Text()
		if err != nil {
			return core.Outcome{}, err
		}
		if media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); text != "" && slices.Contains(o.Text, Location(media)) {
			outcome.Structured, err = json.Marshal(text)
			return outcome, err
		}
		outcome.Structured = json.RawMessage(cmp.Or(text, "null"))
	}
	return outcome, nil
}

// body is value as the whole request body, and the Content-Type it is sent with.
func (p Parameter) body(value any) ([]byte, string, error) {
	if p.In != Form && p.In != Multipart {
		return p.In.payload(value)
	}
	body, ok := value.(map[string]any)
	if !ok {
		return nil, "", core.Refusal("A form body must be an object.")
	}
	if p.In == Form {
		data, err := p.form(body)
		return data, string(Form), err
	}
	return p.multipart(body)
}

// form is body as a form body: the pairs of each of its properties, encoded as a [form] is, with a space as "+".
//
// [form]: https://url.spec.whatwg.org/#urlencoded-serializing
func (p Parameter) form(body map[string]any) ([]byte, error) {
	var pairs []core.Pair
	var err error
	for _, name := range slices.Sorted(maps.Keys(body)) {
		if pairs, err = p.Fields[name].pairs(pairs, name, body[name], url.QueryEscape); err != nil {
			return nil, err
		}
	}
	return []byte(core.Join(pairs, "&")), nil
}

// multipart is body as a multipart/form-data body: a part for each property, and for each item of an array, as its
// [Encoding Object] has it. A property with a style is its [query pairs], a part for each, with neither percent-encoding
// nor "=" and "&". A part's Content-Disposition is form-data with the part's [name], quoted, and no filename: the
// specification lets it be left out when none is available, and the agent supplies none.
//
// [Encoding Object]: https://spec.openapis.org/oas/v3.2.0.html#encoding-by-name
// [query pairs]: https://spec.openapis.org/oas/v3.2.0.html#appendix-c-using-rfc6570-based-serialization
// [name]: https://www.rfc-editor.org/rfc/rfc7578.html#section-4.2
func (p Parameter) multipart(body map[string]any) ([]byte, string, error) {
	var data bytes.Buffer
	form := multipart.NewWriter(&data)
	write := func(name string, in Location, value any) error {
		content, contentType, err := in.payload(value)
		if err != nil {
			return err
		}
		part, err := form.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="` + quoted.Replace(name) + `"`}, "Content-Type": {contentType},
		})
		if err == nil {
			_, err = part.Write(content)
		}
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(body)) {
		style := p.Fields[name]
		if style.In == Query || style.In == DeepObject {
			pairs, err := style.pairs(nil, name, body[name], verbatim)
			if err != nil {
				return nil, "", err
			}
			for _, pair := range pairs {
				if err := write(pair.Name, Text, pair.Value); err != nil {
					return nil, "", err
				}
			}
			continue
		}
		items, ok := body[name].([]any)
		if !ok {
			items = []any{body[name]}
		}
		for _, item := range items {
			in := cmp.Or(style.In, Text)
			switch item.(type) {
			case nil:
				continue
			case map[string]any, []any:
				in = cmp.Or(style.In, JSON)
			}
			if err := write(name, in, item); err != nil {
				return nil, "", err
			}
		}
	}
	if err := form.Close(); err != nil {
		return nil, "", err
	}
	return data.Bytes(), form.FormDataContentType(), nil
}

// quoted escapes a part name for its quoted parameter as an [HTML form] does, and leaves the rest in [UTF-8].
//
// [HTML form]: https://html.spec.whatwg.org/multipage/form-control-infrastructure.html#multipart-form-data
// [UTF-8]: https://www.rfc-editor.org/rfc/rfc7578.html#section-5.1.1
var quoted = strings.NewReplacer(`"`, "%22", "\r", "%0D", "\n", "%0A")

func verbatim(text string) string { return text }

// pairs adds to pairs those that carry value in s. A field without a style is its [content]: JSON for an object or an
// array inside an array, the text of any other value, and [one pair per item] of an array.
//
// [content]: https://spec.openapis.org/oas/v3.2.0.html#fixed-fields-for-rfc6570-style-serialization
// [one pair per item]: https://spec.openapis.org/oas/v3.2.0.html#encoding-by-name
func (s Style) pairs(pairs []core.Pair, name string, value any, escape func(string) string) ([]core.Pair, error) {
	name = escape(name)
	text := scalar
	switch s.In {
	case DeepObject:
		return deepObject(pairs, name, value, escape)
	case JSON, Text, "":
		if object, ok := value.(map[string]any); ok {
			value = []any{object}
		}
		text, s.Explode = s.content, true
	}
	part, err := argumentOf(value, text, escape)
	return append(pairs, part.form(name, s.Explode)...), err
}

func (s Style) content(value any) (string, error) {
	text, err := scalar(value)
	if s.In == JSON || s.In == "" && err != nil {
		data, err := json.Marshal(value)
		return string(data), err
	}
	return text, err
}

// deepObject adds to pairs each scalar in value, named after its path. OpenAPI leaves arrays and objects inside an
// object [not defined], and om chooses a level of brackets for each, with an array's indices as its keys:
// items[0][price]. A key that contains a bracket would [read as another path], so it is refused.
//
// [not defined]: https://spec.openapis.org/oas/v3.2.0.html#style-values
// [read as another path]: https://spec.openapis.org/oas/v3.2.0.html#percent-encoding-and-illegal-or-reserved-delimiters
func deepObject(pairs []core.Pair, name string, value any, escape func(string) string) ([]core.Pair, error) {
	var err error
	switch value := value.(type) {
	case nil:
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(value)) {
			if strings.ContainsAny(key, "[]") {
				return nil, core.Refusal(fmt.Sprintf("The key %q of a deepObject contains a bracket.", key))
			}
			if pairs, err = deepObject(pairs, name+escape("["+key+"]"), value[key], escape); err != nil {
				return nil, err
			}
		}
	case []any:
		for i, item := range value {
			if pairs, err = deepObject(pairs, name+escape("["+strconv.Itoa(i)+"]"), item, escape); err != nil {
				return nil, err
			}
		}
	default:
		text, err := scalar(value)
		return append(pairs, core.Pair{Name: name, Value: escape(text)}), err
	}
	return pairs, nil
}

type argument struct {
	items   []string
	entries []core.Pair
}

// scalar is value as text. An integer keeps every digit.
func scalar(value any) (string, error) {
	switch value := value.(type) {
	case []any, map[string]any:
		return "", core.Refusal("Parameters must be scalars or flat collections.")
	case json.Number:
		number, err := jsontext.AppendFormat(nil, value, jsontext.CanonicalizeRawFloats(true))
		return string(number), err
	}
	return fmt.Sprint(value), nil
}

func argumentOf(value any, text func(any) (string, error), escape func(string) string) (argument, error) {
	var result argument
	if object, ok := value.(map[string]any); ok {
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if object[key] == nil {
				continue
			}
			part, err := text(object[key])
			if err != nil {
				return argument{}, err
			}
			result.entries = append(result.entries, core.Pair{Name: escape(key), Value: escape(part)})
		}
		return result, nil
	}
	items, ok := value.([]any)
	if !ok {
		items = []any{value}
	}
	for _, item := range items {
		if item == nil {
			continue
		}
		part, err := text(item)
		if err != nil {
			return argument{}, err
		}
		result.items = append(result.items, escape(part))
	}
	return result, nil
}

// undefined reports whether a has no value to send: https://www.rfc-editor.org/rfc/rfc6570.html#section-2.3
func (a argument) undefined() bool { return a.items == nil && a.entries == nil }

func (a argument) simple(explode bool) string {
	if explode && a.entries != nil {
		return core.Join(a.entries, ",")
	}
	parts := a.items
	for _, entry := range a.entries {
		parts = append(parts, entry.Name, entry.Value)
	}
	return strings.Join(parts, ",")
}

func (a argument) form(name string, explode bool) []core.Pair {
	if !explode && !a.undefined() {
		return []core.Pair{{Name: name, Value: a.simple(false)}}
	}
	pairs := a.entries
	for _, item := range a.items {
		pairs = append(pairs, core.Pair{Name: name, Value: item})
	}
	return pairs
}
