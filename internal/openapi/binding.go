package openapi

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Format is the version of the OpenAPI model this package writes and serves. Raise it when a model of the current format can no longer be served the way this package would serve it,
// including when core's shared encoding of tools, inputs, credentials or definitions changes; every stored OpenAPI
// model then needs compiling again, and no other protocol's model is affected.
const Format = 1

// Operation is one OpenAPI operation: the tool it is listed as and the HTTP request it sends.
type Operation struct {
	core.Tool
	Method     string        `json:"method"`
	Path       string        `json:"path"`
	Parameters []Parameter   `json:"parameters,omitempty"`
	Body       bool          `json:"body,omitempty"`
	Security   core.Security `json:"security,omitempty"`
}

type Parameter struct {
	Name    string   `json:"name"`
	In      Location `json:"in"`
	Explode bool     `json:"explode,omitempty"`
}

// Location is where an argument is sent, serialized in the style OpenAPI defines for it there:
// simple in a path or header, form in a query or cookie, and deepObject for a query object.
// https://spec.openapis.org/oas/v3.2.0.html#style-values
type Location string

const (
	Path       Location = "path"
	Header     Location = "header"
	Query      Location = "query"
	DeepObject Location = "deepObject"
	Cookie     Location = "cookie"
)

func (l *Location) UnmarshalText(text []byte) error {
	*l = Location(text)
	if !slices.Contains([]Location{Path, Header, Query, DeepObject, Cookie}, *l) {
		return fmt.Errorf("unknown parameter location %q", text)
	}
	return nil
}

// Decode reads the operations of a model whose format is Format. An operation this package cannot send, such as one
// with an unknown parameter location or credential, or a path that does not begin with "/", fails the whole model.
func Decode(data json.RawMessage) ([]core.Operation, error) {
	var operations []Operation
	if err := json.Unmarshal(data, &operations); err != nil {
		return nil, err
	}
	decoded := make([]core.Operation, len(operations))
	for i, o := range operations {
		if !strings.HasPrefix(o.Path, "/") {
			return nil, fmt.Errorf("operation %s: path %q does not begin with \"/\"", o.Name, o.Path)
		}
		decoded[i] = o
	}
	return decoded, nil
}

func (o Operation) Listing() core.Tool { return o.Tool }

// Annotations follow HTTP's method semantics: GET, HEAD and OPTIONS are safe, PUT and DELETE idempotent.
// https://www.rfc-editor.org/rfc/rfc9110.html#section-9.2
func (o Operation) Annotations() *mcp.ToolAnnotations {
	switch o.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return &mcp.ToolAnnotations{ReadOnlyHint: true}
	case http.MethodPut, http.MethodDelete:
		return &mcp.ToolAnnotations{IdempotentHint: true}
	}
	return nil
}

var dotSegment = regexp.MustCompile(`(?i)^(?:\.|%2e){1,2}$`)

// Request serializes each parameter in its location's style, substitutes the path, and sends the body argument's raw
// bytes as the JSON body, so numbers keep their precision.
func (o Operation) Request(arguments core.Arguments) (core.Request, error) {
	values := arguments.Values
	paths := map[string]string{}
	r := core.Request{Method: o.Method, Header: http.Header{}, Security: o.Security}
	if o.OutputSchema != nil {
		r.Header.Set("Accept", "application/json")
	}
	for _, parameter := range o.Parameters {
		escape := core.Encode
		if parameter.In == Header {
			escape = func(value string) string { return value }
		}
		value, err := argumentOf(values[parameter.Name], escape)
		if err != nil {
			return core.Request{}, err
		}
		if value.items == nil && value.entries == nil {
			continue
		}
		name := core.Encode(parameter.Name)
		switch parameter.In {
		case Path:
			paths[parameter.Name] = value.simple(parameter.Explode)
		case Header:
			r.Header.Set(parameter.Name, value.simple(parameter.Explode))
		case Query:
			r.Query = append(r.Query, value.form(name, parameter.Explode)...)
		case Cookie:
			r.Cookies = append(r.Cookies, value.form(name, parameter.Explode)...)
		case DeepObject:
			if value.entries == nil {
				return core.Request{}, core.Refusal("A deepObject parameter must be an object.")
			}
			for _, entry := range value.entries {
				r.Query = append(r.Query, core.Pair{Name: name + "%5B" + entry.Name + "%5D", Value: entry.Value})
			}
		}
	}
	var missing error
	r.Path = placeholder.ReplaceAllStringFunc(o.Path, func(field string) string {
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
	if _, ok := values["body"]; ok && o.Body {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(arguments.Raw, &fields); err != nil {
			return core.Request{}, err
		}
		r.Body = fields["body"]
	}
	return r, nil
}

// Result treats any 2xx as success. The whole body is the text, and, when the operation has an output schema, the
// structured result: the body parsed as JSON, or null when it is empty.
func (o Operation) Result(response core.Response) (core.Outcome, error) {
	switch {
	case response.Status/100 != 2 && response.Body != "":
		return core.Outcome{}, core.Refusal(fmt.Sprintf("HTTP %d: %s", response.Status, response.Body))
	case response.Status/100 != 2:
		return core.Outcome{}, core.Refusal(fmt.Sprintf("HTTP %d", response.Status))
	}
	outcome := core.Outcome{Text: response.Body}
	if o.OutputSchema != nil {
		outcome.Structured = json.RawMessage(cmp.Or(response.Body, "null"))
	}
	return outcome, nil
}

type argument struct {
	items   []string
	entries []core.Pair
}

func argumentOf(value any, escape func(string) string) (argument, error) {
	var result argument
	scalar := func(part any) (string, error) {
		switch part := part.(type) {
		case []any, map[string]any:
			return "", core.Refusal("Parameters must be scalars or flat collections.")
		case float64:
			number, err := json.Marshal(part)
			return escape(string(number)), err
		}
		return escape(fmt.Sprint(part)), nil
	}
	if object, ok := value.(map[string]any); ok {
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if object[key] == nil {
				continue
			}
			part, err := scalar(object[key])
			if err != nil {
				return argument{}, err
			}
			result.entries = append(result.entries, core.Pair{Name: escape(key), Value: part})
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
		part, err := scalar(item)
		if err != nil {
			return argument{}, err
		}
		result.items = append(result.items, part)
	}
	return result, nil
}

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
	if !explode {
		return []core.Pair{{Name: name, Value: a.simple(false)}}
	}
	pairs := a.entries
	for _, item := range a.items {
		pairs = append(pairs, core.Pair{Name: name, Value: item})
	}
	return pairs
}
