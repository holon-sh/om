// Package collection compiles an [OpenCollection] 1 document directly into a core.Draft of [rest] HTTP operations.
// Only this package knows OpenCollection's schema and variable/auth inheritance rules.
//
// [OpenCollection]: https://schema.opencollection.com/opencollection/v1.0.0.json
package collection

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/rest"
	"go.yaml.in/yaml/v4"
)

type document struct {
	Info    struct{ Name, Summary, Version string }
	Docs    text
	Request scope
	Config  struct{ Environments []scope }
	Items   []item
	Bundled *bool
}

// scope holds headers, variables, and auth inherited from the collection, a folder, an environment, or a request.
type scope struct {
	Headers, Variables []field
	Auth               json.RawMessage
}

type item struct {
	Info struct {
		Name, Type  string
		Description text
	}
	Items   []item
	Request scope
	HTTP    struct {
		Method, URL string
		Params      []field
		Body        json.RawMessage
		scope
	}
	Runtime scope
	Docs    text
}

// field is a header, a parameter, a variable, or a field of a form body.
type field struct {
	Name, Type, ContentType string
	Value                   any
	Description             text
	Disabled                bool
}

// text is a description or documentation: a string, or an object whose content is one.
type text string

func (t *text) UnmarshalJSON(data []byte) error {
	var described struct{ Content string }
	if json.Unmarshal(data, &described) == nil {
		*t = text(described.Content)
		return nil
	}
	return json.Unmarshal(data, (*string)(t))
}

var (
	variableName = regexp.MustCompile(`\{\{\s*([^{}\s]+)\s*\}\}`)
	pathVariable = regexp.MustCompile(`(^|/):([A-Za-z_][A-Za-z0-9_.-]*)`)
)

// Draft compiles one OpenCollection 1 document into a core.Draft of HTTP operations. Each HTTP request becomes one
// operation, named after the request, sent to its own server with the first valid request's server as the document's.
func Draft(data []byte) (core.Draft, error) {
	var tree any
	if err := yaml.Unmarshal(data, &tree); err != nil {
		return core.Draft{}, fmt.Errorf("load OpenCollection document: %w", err)
	}
	encoded, err := json.Marshal(tree)
	if err != nil {
		return core.Draft{}, fmt.Errorf("load OpenCollection document: %w", err)
	}
	var doc document
	if err := json.Unmarshal(encoded, &doc); err != nil {
		return core.Draft{}, fmt.Errorf("load OpenCollection document: %w", err)
	}
	c := compiler{
		environments: doc.Config.Environments,
		draft:        core.Draft{Title: doc.Info.Name, Version: doc.Info.Version, Description: cmp.Or(string(doc.Docs), doc.Info.Summary)},
		schemes:      map[string]core.Credential{},
	}
	c.add(doc.Items, []scope{doc.Request})
	if len(c.draft.Candidates) == 0 {
		err := errors.New("the collection has no HTTP request om can send")
		switch {
		case doc.Bundled != nil && !*doc.Bundled:
			err = fmt.Errorf("%w: its bundled field is false, so its requests are in other files, and om reads one", err)
		case len(c.draft.Omitted) != 0:
			err = fmt.Errorf("%w (first omission: %s)", err, c.draft.Omitted[0])
		}
		return core.Draft{}, err
	}
	c.draft.Server = c.draft.Candidates[0].Value.(rest.Operation).Server
	for i, candidate := range c.draft.Candidates {
		if op := candidate.Value.(rest.Operation); op.Server == c.draft.Server {
			op.Server = ""
			c.draft.Candidates[i].Value = op
		}
	}
	return c.draft, nil
}

type compiler struct {
	environments []scope
	draft        core.Draft
	schemes      map[string]core.Credential
}

func (c *compiler) add(items []item, scopes []scope) {
	for _, it := range items {
		switch it.Info.Type {
		case "folder":
			c.add(it.Items, append(slices.Clip(scopes), it.Request))
		case "http":
			op, needs, err := c.request(it, scopes)
			if err != nil {
				c.draft.Omitted = append(c.draft.Omitted, core.Omission{Operation: it.Info.Name, Reason: err.Error()})
				continue
			}
			c.draft.Candidates = append(c.draft.Candidates, core.Candidate[core.Operation]{Value: op, Needs: needs, Where: it.Info.Name})
		default:
			c.draft.Omitted = append(c.draft.Omitted, core.Omission{
				Operation: it.Info.Name, Reason: fmt.Sprintf("%s requests are unsupported", cmp.Or(it.Info.Type, "untyped")),
			})
		}
	}
}

func (c *compiler) request(it item, scopes []scope) (rest.Operation, []core.Need, error) {
	method := strings.ToUpper(it.HTTP.Method)
	if !rest.ValidMethod(method) {
		return rest.Operation{}, nil, fmt.Errorf("HTTP method %s is unsupported", method)
	}
	address, _, _ := strings.Cut(it.HTTP.URL, "?")
	scheme, start := strings.Index(address, "://"), 0
	switch {
	case scheme >= 0:
		start = scheme + len("://")
	case !strings.HasPrefix(address, "{{"):
		return rest.Operation{}, nil, errors.New("its URL names no host")
	}
	base, path := address, "/"
	if slash := strings.IndexByte(address[start:], '/'); slash >= 0 {
		base, path = address[:start+slash], address[start+slash:]
	}
	server, needs, err := rest.ResolveServer(variableName.ReplaceAllString(base, "{$1}"), func(name string) (core.Input, bool) {
		v := c.variable(name, it, scopes)
		return core.Input{Default: &v}, v != ""
	}, nil)
	if err != nil {
		return rest.Operation{}, nil, err
	}
	auth, authNeeds, err := c.security(it.HTTP.Auth, scopes)
	if err != nil {
		return rest.Operation{}, nil, err
	}
	needs = append(needs, authNeeds...)
	path = variableName.ReplaceAllString(pathVariable.ReplaceAllString(path, "$1{$2}"), "{$1}")

	op := rest.Operation{
		Tool:     core.Tool{Name: rest.ToolName(it.Info.Name, method, path), Title: it.Info.Name, Description: cmp.Or(string(it.Info.Description), string(it.Docs))},
		Server:   server,
		Method:   method,
		Path:     path,
		Security: auth,
	}
	var args rest.Args
	addParam := func(name string, in rest.Location, f field) error {
		if err := args.Add(name, stringSchema(f.Value), string(f.Description), in == rest.Path); err != nil {
			return err
		}
		op.Parameters = append(op.Parameters, rest.Parameter{Name: name, Style: rest.Style{In: in, Explode: in == rest.Query}})
		return nil
	}
	headers := map[string]field{}
	for _, s := range append(slices.Clip(scopes), it.HTTP.scope) {
		for _, h := range s.Headers {
			if !h.Disabled {
				headers[strings.ToLower(h.Name)] = h
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(headers)) {
		h := headers[key]
		if rest.IgnoreHeader(h.Name) {
			continue
		}
		if !core.SendableHeader(h.Name) {
			return rest.Operation{}, nil, fmt.Errorf("header parameter %q cannot be sent", h.Name)
		}
		if err := addParam(h.Name, rest.Header, h); err != nil {
			return rest.Operation{}, nil, err
		}
	}
	pathMeta, queryParams := map[string]field{}, map[string]field{}
	for _, p := range it.HTTP.Params {
		if p.Disabled {
			continue
		}
		if p.Type == "path" {
			pathMeta[p.Name] = p
		} else {
			queryParams[p.Name] = p
		}
	}
	var seenPath []string
	for _, match := range rest.Placeholder.FindAllStringSubmatch(path, -1) {
		if name := match[1]; !slices.Contains(seenPath, name) {
			seenPath = append(seenPath, name)
			if err := addParam(name, rest.Path, pathMeta[name]); err != nil {
				return rest.Operation{}, nil, err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(queryParams)) {
		if err := addParam(name, rest.Query, queryParams[name]); err != nil {
			return rest.Operation{}, nil, err
		}
	}
	bodySchema, bodyParam, err := requestBody(it.HTTP.Body)
	if err != nil {
		return rest.Operation{}, nil, err
	}
	if bodySchema != nil {
		if err := args.Add("body", bodySchema, "", true); err != nil {
			return rest.Operation{}, nil, err
		}
		if op.Body = bodyParam.In == rest.JSON; !op.Body {
			op.Parameters = append(op.Parameters, bodyParam)
		}
	}
	op.InputSchema, err = args.Marshal()
	return op, needs, err
}

// variable is the value of name for it: its own, then each folder's from the innermost, then the first environment's
// that sets it, then the collection's.
func (c *compiler) variable(name string, it item, scopes []scope) string {
	ordered := []scope{it.Runtime}
	for i := len(scopes) - 1; i > 0; i-- {
		ordered = append(ordered, scopes[i])
	}
	ordered = append(append(ordered, c.environments...), scopes[0])
	for _, s := range ordered {
		for _, v := range s.Variables {
			if v.Name == name && !v.Disabled {
				if value := valueOf(v.Value); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

// valueOf is a variable's value: a string, a typed value's data, or the selected one of its variants.
func valueOf(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case map[string]any:
		data, _ := value["data"].(string)
		return data
	case []any:
		for _, variant := range value {
			if variant, ok := variant.(map[string]any); ok && variant["selected"] == true {
				return valueOf(variant["value"])
			}
		}
	}
	return ""
}

// security is what a request sends: no auth when it names none, and when it inherits, the auth of its innermost
// folder that has one, else the collection's.
func (c *compiler) security(auth json.RawMessage, scopes []scope) (core.Security, []core.Need, error) {
	if string(auth) == `"inherit"` {
		auth = nil
		for i := len(scopes) - 1; i >= 0 && auth == nil; i-- {
			if s := scopes[i].Auth; len(s) != 0 && string(s) != `"inherit"` && string(s) != "null" {
				auth = s
			}
		}
	}
	var given struct{ Type, Token, Username, Value, Key, Placement string }
	if json.Unmarshal(auth, &given) != nil || given.Type == "" {
		return nil, nil, nil
	}
	var build func(name string) (core.Credential, []core.Need)
	switch given.Type {
	case "bearer":
		build = rest.Bearer
	case "basic":
		build = rest.Basic
	case "apikey":
		in := cmp.Or(given.Placement, "header")
		build = func(name string) (core.Credential, []core.Need) { return rest.APIKey(name, in, given.Key) }
	default:
		return nil, nil, fmt.Errorf("auth type %q is unsupported", given.Type)
	}
	name := cmp.Or(given.Key, given.Type)
	if match := variableName.FindStringSubmatch(given.Token + given.Username + given.Value); match != nil {
		name = match[1]
	}
	for n, base := 2, name; ; n++ {
		cred, needs := build(name)
		if cred == nil {
			return nil, nil, fmt.Errorf("auth %q cannot be sent", given.Type)
		}
		if existing, exists := c.schemes[name]; !exists || existing == cred {
			c.schemes[name] = cred
			return core.Security{cred}, needs, nil
		}
		name = base + "_" + strconv.Itoa(n)
	}
}

// requestBody is the schema and wire parameter for a request body, or nil when the request has none.
func requestBody(raw json.RawMessage) (map[string]any, rest.Parameter, error) {
	var variants []struct {
		Selected bool
		Body     json.RawMessage
	}
	if json.Unmarshal(raw, &variants) == nil {
		raw = nil
		for i, variant := range variants {
			if i == 0 || variant.Selected {
				raw = variant.Body
			}
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, rest.Parameter{}, nil
	}
	var body struct {
		Type string
		Data json.RawMessage
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, rest.Parameter{}, fmt.Errorf("request body: %w", err)
	}
	switch body.Type {
	case "":
		return nil, rest.Parameter{}, nil
	case "json":
		shape := map[string]any{}
		var data string
		var example any
		if json.Unmarshal(body.Data, &data) == nil && !strings.Contains(data, "{{") && json.Unmarshal([]byte(data), &example) == nil {
			shape["examples"] = []any{example}
		}
		return shape, rest.Parameter{Name: "body", Style: rest.Style{In: rest.JSON}}, nil
	case "text":
		var data string
		json.Unmarshal(body.Data, &data)
		return stringSchema(data), rest.Parameter{Name: "body", Style: rest.Style{In: rest.Text}}, nil
	case "form-urlencoded", "multipart-form":
		in := rest.Form
		if body.Type == "multipart-form" {
			in = rest.Multipart
		}
		var fields []field
		json.Unmarshal(body.Data, &fields)
		props, styles := map[string]any{}, map[string]rest.Style{}
		for _, f := range fields {
			if f.Disabled {
				continue
			}
			prop := stringSchema(f.Value)
			if f.Type == "file" && in == rest.Multipart {
				ct := rest.Location(cmp.Or(f.ContentType, "application/octet-stream"))
				if !rest.Concrete(ct) {
					return nil, rest.Parameter{}, fmt.Errorf("request body property %q is binary of content type %s, which is not one media type", f.Name, ct)
				}
				prop = fileSchema(ct)
				styles[f.Name] = rest.Style{In: ct}
			}
			if f.Description != "" {
				prop["description"] = string(f.Description)
			}
			props[f.Name] = prop
		}
		return map[string]any{"type": "object", "properties": props}, rest.Parameter{Name: "body", Style: rest.Style{In: in}, Fields: styles}, nil
	case "file":
		var files []struct {
			ContentType string
			Selected    bool
		}
		json.Unmarshal(body.Data, &files)
		var ct rest.Location
		for i, f := range files {
			if i == 0 || f.Selected {
				ct = rest.Location(f.ContentType)
			}
		}
		ct = cmp.Or(ct, rest.Location("application/octet-stream"))
		if !rest.Concrete(ct) {
			return nil, rest.Parameter{}, fmt.Errorf("request body media type %s is unsupported", ct)
		}
		return fileSchema(ct), rest.Parameter{Name: "body", Style: rest.Style{In: ct}}, nil
	}
	return nil, rest.Parameter{}, fmt.Errorf("request body type %q is unsupported", body.Type)
}

func stringSchema(value any) map[string]any {
	schema := map[string]any{"type": "string"}
	if value, ok := value.(string); ok && value != "" && !strings.Contains(value, "{{") {
		schema["examples"] = []any{value}
	}
	return schema
}

// fileSchema matches rest.Location.payload: JSON carries any JSON value, text/* carries UTF-8 text, and any other media
// type carries base64-encoded bytes.
func fileSchema(in rest.Location) map[string]any {
	switch {
	case in == rest.JSON:
		return map[string]any{}
	case rest.Textual(in):
		return map[string]any{"type": "string"}
	}
	return map[string]any{"type": "string", "contentEncoding": "base64", "contentMediaType": string(in)}
}
