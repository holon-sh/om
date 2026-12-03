package openapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
)

var toolNameChar = regexp.MustCompile(`[^A-Za-z0-9_.-]|^[.-]|[.-]$`)

func compileOperation(builder schemaBuilder, item *openapi3.PathItem, op *openapi3.Operation, method, path string, ignored ...string) (Operation, []core.Need, error) {
	// A path key begins with a forward slash, as core.Request requires:
	// https://spec.openapis.org/oas/v3.2.0.html#paths-object
	if !strings.HasPrefix(path, "/") {
		return Operation{}, nil, errors.New(`the path does not begin with "/"`)
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete, http.MethodPost, http.MethodPatch:
	default:
		return Operation{}, nil, fmt.Errorf("HTTP method %s is unsupported", method)
	}
	server, variables, err := operationServer(item, op, builder.location, builder.server)
	if err != nil {
		return Operation{}, nil, err
	}
	auth, inputs, err := compileSecurity(builder.doc, op)
	if err != nil {
		return Operation{}, nil, err
	}
	inputs = append(inputs, variables...)
	tool := Operation{
		Tool:   core.Tool{Name: toolName(op, method, path), Title: op.Summary, Description: op.Description},
		Server: server, Method: method, Path: path, Security: auth,
	}
	properties := map[string]any{}
	var required []string
	argument := func(name string, shape any, description string, isRequired bool) error {
		if _, taken := properties[name]; taken {
			return fmt.Errorf("more than one parameter or request body maps to the tool argument %q", name)
		}
		if fields, ok := shape.(map[string]any); ok && description != "" {
			fields["description"] = description
		}
		properties[name] = shape
		if isRequired {
			required = append(required, name)
		}
		return nil
	}
	for _, param := range effectiveParameters(item, op) {
		if ignoreHeader(param, ignored) {
			continue
		}
		style, err := compileStyle(param)
		if err != nil {
			return Operation{}, nil, err
		}
		shape, err := builder.convert(param.Schema)
		if err != nil {
			return Operation{}, nil, fmt.Errorf("parameter %q: %w", param.Name, err)
		}
		if err := argument(param.Name, shape, param.Description, param.Required); err != nil {
			return Operation{}, nil, err
		}
		tool.Parameters = append(tool.Parameters, Parameter{Name: param.Name, Style: style})
	}
	// A GET or HEAD request body has no defined meaning, so a client SHOULD NOT send one unless the origin server has
	// said it has a purpose. An optional body is left out; a required one is that statement, and is sent.
	// https://spec.openapis.org/oas/v3.2.0.html#operation-request-body
	// https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.1
	if op.RequestBody != nil && (op.RequestBody.Value.Required || method != http.MethodGet && method != http.MethodHead) {
		body := op.RequestBody.Value
		in, content := bodyContent(body.Content)
		switch {
		case content == nil:
			return Operation{}, nil, fmt.Errorf("request body media type %s is unsupported (only %s, %s, %s, text/* and raw binary are)", strings.Join(slices.Sorted(maps.Keys(body.Content)), ", "), JSON, Form, Multipart)
		case (in == Form || in == Multipart) && fieldless(content.Schema):
		default:
			schema, parts := content.Schema, map[string]Location{}
			switch {
			case in == Multipart:
				schema, parts = multipartSchema(schema, content.Encoding)
			case in != JSON && in != Form && !textual(in):
				schema = encoded(schema, in)
			}
			shape, err := builder.convert(schema)
			if err != nil {
				return Operation{}, nil, fmt.Errorf("request body: %w", err)
			}
			if err := argument("body", shape, body.Description, body.Required); err != nil {
				return Operation{}, nil, err
			}
			if tool.Body = in == JSON; !tool.Body {
				var fields map[string]Style
				if in == Form || in == Multipart {
					if fields, err = compileFields(content.Encoding, parts); err != nil {
						return Operation{}, nil, err
					}
				}
				tool.Parameters = append(tool.Parameters, Parameter{Name: "body", Style: Style{In: in}, Fields: fields})
			}
		}
	}
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) != 0 {
		schema["required"] = required
	}
	result, err := resultSchema(builder, method, op)
	if err != nil {
		return Operation{}, nil, err
	}
	tool.InputSchema, err = json.Marshal(schema)
	if err == nil && result != nil {
		tool.OutputSchema, err = json.Marshal(result)
	}
	return tool, inputs, err
}

// toolName follows the MCP tool name format: https://github.com/modelcontextprotocol/modelcontextprotocol/issues/986
func toolName(op *openapi3.Operation, method, path string) string {
	name := op.OperationID
	if name == "" {
		name = strings.ToLower(method) + "_" + strings.TrimPrefix(path, "/")
	}
	name = toolNameChar.ReplaceAllString(name[:min(len(name), 128)], "_")
	if slices.Contains([]string{
		"constructor", "__defineGetter__", "__defineSetter__", "hasOwnProperty", "__lookupGetter__",
		"__lookupSetter__", "isPrototypeOf", "propertyIsEnumerable", "toString", "valueOf", "__proto__", "toLocaleString",
	}, name) {
		name = "_" + name
	}
	return name
}

func effectiveParameters(item *openapi3.PathItem, op *openapi3.Operation) []*openapi3.Parameter {
	type key struct{ in, name string }
	effective := map[key]*openapi3.Parameter{}
	for _, params := range []openapi3.Parameters{item.Parameters, op.Parameters} {
		for _, ref := range params {
			p := ref.Value
			name := p.Name
			if p.In == openapi3.ParameterInHeader {
				name = strings.ToLower(name)
			}
			effective[key{p.In, name}] = p
		}
	}
	return slices.SortedFunc(maps.Values(effective), func(a, b *openapi3.Parameter) int {
		if order := strings.Compare(a.In, b.In); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	})
}

func ignoreHeader(p *openapi3.Parameter, ignored []string) bool {
	return p.In == openapi3.ParameterInHeader &&
		slices.Contains(append([]string{"accept", "content-type", "authorization"}, ignored...), strings.ToLower(p.Name))
}

// styles are the styles om sends in each location, besides deepObject in a query.
// https://spec.openapis.org/oas/v3.2.0.html#style-values
var styles = map[Location]string{
	Path: openapi3.SerializationSimple, Header: openapi3.SerializationSimple,
	Query: openapi3.SerializationForm, Cookie: openapi3.SerializationForm,
}

func compileStyle(p *openapi3.Parameter) (Style, error) {
	in := Location(p.In)
	serialization, err := p.SerializationMethod()
	switch {
	case err != nil:
		return Style{}, err
	case len(p.Content) != 0:
		return Style{}, fmt.Errorf("%s parameter %q is described by content, which is unsupported", in, p.Name)
	case in == Header && !core.SendableHeader(p.Name):
		return Style{}, fmt.Errorf("header parameter %q cannot be sent", p.Name)
	case serialization.Style == styles[in]:
		return Style{In: in, Explode: serialization.Explode}, nil
	case in == Query && serialization.Style == openapi3.SerializationDeepObject && serialization.Explode:
		return Style{In: DeepObject, Explode: true}, nil
	}
	return Style{}, fmt.Errorf("%s parameter %q uses style %s, which is unsupported", in, p.Name, serialization.Style)
}

// fieldless reports whether a form of schema admits no property. The only body it describes is empty, so its operation
// is compiled as one without a body.
func fieldless(schema *openapi3.SchemaRef) bool {
	if schema == nil {
		return false
	}
	closed := schema.Value.AdditionalProperties.Has
	return closed != nil && !*closed && len(schema.Value.Properties) == 0 && len(schema.Value.PatternProperties) == 0
}

func bodyContent(content openapi3.Content) (Location, *openapi3.MediaType) {
	var chosen Location
	for _, key := range slices.Sorted(maps.Keys(content)) {
		if in := Location(key); rank(content, in) >= 0 && (chosen == "" || rank(content, in) < rank(content, chosen)) {
			chosen = in
		}
	}
	return chosen, content[string(chosen)]
}

// rank orders the media types om sends a request body as, JSON, then a form, then a multipart form, then a text type,
// then a type whose schema is raw binary, and is -1 for any other. A media range such as text/* names no type to send:
// https://spec.openapis.org/oas/v3.2.0.html#media-types
func rank(content openapi3.Content, in Location) int {
	switch {
	case in == JSON:
		return 0
	case in == Form:
		return 1
	case in == Multipart:
		return 2
	case !concrete(in):
		return -1
	case textual(in):
		return 3
	case raw(content[string(in)].Schema):
		return 4
	}
	return -1
}

// raw reports whether schema describes raw binary: in [OAS 3.0] a string of format binary, and in [OAS 3.1] and later a
// schema that constrains nothing, with at most a contentMediaType and no contentEncoding.
//
// [OAS 3.0]: https://spec.openapis.org/oas/v3.0.4.html#considerations-for-file-uploads
// [OAS 3.1]: https://spec.openapis.org/oas/v3.2.0.html#working-with-binary-data
func raw(schema *openapi3.SchemaRef) bool {
	if schema == nil {
		return true
	}
	value := schema.Value
	return value.Type.Is("string") && value.Format == "binary" || value.ContentEncoding == "" && value.IsEmpty()
}

// encoded is schema as the base64 string that carries raw binary of media type in in a JSON argument:
// https://spec.openapis.org/oas/v3.2.0.html#working-with-binary-data
func encoded(schema *openapi3.SchemaRef, in Location) *openapi3.SchemaRef {
	var value openapi3.Schema
	if schema != nil {
		value = *schema.Value
	}
	value.Type, value.Format, value.ContentEncoding, value.ContentMediaType = &openapi3.Types{"string"}, "", "base64", string(in)
	return &openapi3.SchemaRef{Value: &value}
}

// compileFields are the form's binary parts and the properties whose Encoding Object gives a style or a content type.
// A property with style, explode or allowReserved is serialized as a [query parameter], and then its contentType is
// ignored.
//
// [query parameter]: https://spec.openapis.org/oas/v3.2.0.html#fixed-fields-for-rfc6570-style-serialization
func compileFields(encodings openapi3.Encodings, parts map[string]Location) (map[string]Style, error) {
	fields := map[string]Style{}
	for name, in := range parts {
		if !concrete(in) {
			return nil, fmt.Errorf("request body property %q is binary of content type %s, which is not one media type", name, in)
		}
		fields[name] = Style{In: in}
	}
	for _, name := range slices.Sorted(maps.Keys(encodings)) {
		encoding := cmp.Or(encodings[name], &openapi3.Encoding{})
		switch in := Location(encoding.ContentType); {
		case encoding.Style != "" || encoding.Explode != nil || encoding.AllowReserved:
			style, err := compileStyle(&openapi3.Parameter{Name: name, In: openapi3.ParameterInQuery, Style: encoding.Style, Explode: encoding.Explode})
			if err != nil {
				return nil, fmt.Errorf("request body property %q uses style %s, which is unsupported", name, encoding.Style)
			}
			fields[name] = style
		case parts[name] != "":
		case in == JSON || in == Text:
			fields[name] = Style{In: in}
		case in != "":
			return nil, fmt.Errorf("request body property %q has content type %s, which is unsupported (only %s and %s are)", name, in, JSON, Text)
		}
	}
	return fields, nil
}

// multipartSchema is a multipart form's schema with each property whose schema is raw binary, or an array of it, as the
// base64 that carries it, and the media type each such part is sent as: its contentType, by [default]
// application/octet-stream.
//
// [default]: https://spec.openapis.org/oas/v3.2.0.html#encoding-content-type
func multipartSchema(schema *openapi3.SchemaRef, encodings openapi3.Encodings) (*openapi3.SchemaRef, map[string]Location) {
	parts := map[string]Location{}
	if schema == nil {
		return nil, parts
	}
	form := *schema.Value
	form.Properties = maps.Clone(form.Properties)
	for name, property := range form.Properties {
		in := Location("application/octet-stream")
		if encoding := encodings[name]; encoding != nil && encoding.ContentType != "" {
			in = Location(encoding.ContentType)
		}
		switch items := property.Value.Items; {
		case raw(property):
			form.Properties[name] = encoded(property, in)
		case property.Value.Type.Is("array") && items != nil && raw(items):
			array := *property.Value
			array.Items = encoded(items, in)
			form.Properties[name] = &openapi3.SchemaRef{Value: &array}
		default:
			continue
		}
		parts[name] = in
	}
	return &openapi3.SchemaRef{Value: &form}, parts
}

func destination(credential core.Credential) string {
	key, ok := credential.(core.APIKey)
	switch {
	case !ok:
		return "header authorization"
	case key.In == core.Header:
		return "header " + strings.ToLower(key.Name)
	}
	return string(key.In) + " " + key.Name
}

func compileSecurity(doc *openapi3.T, op *openapi3.Operation) (core.Security, []core.Need, error) {
	requirements := doc.Security
	if op.Security != nil {
		requirements = *op.Security
	}
	if len(requirements) == 0 {
		return nil, nil, nil
	}
	for _, requirement := range requirements {
		auth := make(core.Security, 0, len(requirement))
		var inputs []core.Need
		for _, name := range slices.Sorted(maps.Keys(requirement)) {
			if doc.Components == nil {
				break
			}
			ref := doc.Components.SecuritySchemes[name]
			if ref == nil {
				break
			}
			value, needed := compileScheme(name, ref.Value, requirement[name])
			if value == nil || slices.ContainsFunc(auth, func(c core.Credential) bool { return destination(c) == destination(value) }) {
				break
			}
			auth = append(auth, value)
			inputs = append(inputs, needed...)
		}
		if len(auth) == len(requirement) {
			return auth, inputs, nil
		}
	}
	return nil, nil, errors.New("no security requirement uses only API key, HTTP bearer or HTTP basic schemes, or OAuth 2.0 or OpenID Connect schemes " +
		"whose authorization server's metadata is at the well-known https URL oauth2MetadataUrl or openIdConnectUrl names, " +
		"or, given a transport, states the flows' endpoints and an issuer at their origin or a parent path")
}

// compileScheme returns the credential an operation sends for a scheme and the inputs that supply it. An [OAuth 2.0]
// scheme names its authorization server by oauth2MetadataUrl and an [OpenID Connect] scheme by openIdConnectUrl, and
// scopes are the ones the operation's [security requirement] names.
//
// [OAuth 2.0]: https://spec.openapis.org/oas/v3.2.0.html#security-scheme-oauth2-metadata-url
// [OpenID Connect]: https://spec.openapis.org/oas/v3.2.0.html#security-scheme-open-id-connect-url
// [security requirement]: https://spec.openapis.org/oas/v3.2.0.html#security-requirement-object
func compileScheme(name string, scheme *openapi3.SecurityScheme, scopes []string) (core.Credential, []core.Need) {
	secret := func(suffix string) core.Need {
		return core.Need{
			Input:  core.Input{Name: core.EnvName(name) + suffix},
			Source: "security scheme " + name + strings.ReplaceAll(suffix, "_", " "),
		}
	}
	switch {
	case scheme.Type == "apiKey":
		switch scheme.In {
		case "header":
			if !core.SendableHeader(scheme.Name) {
				return nil, nil
			}
		case "query":
		case "cookie":
			if !core.CookieName(scheme.Name) {
				return nil, nil
			}
		default:
			return nil, nil
		}
		key := secret("")
		return core.APIKey{In: core.Location(scheme.In), Name: scheme.Name, Input: key.Name}, []core.Need{key}
	case scheme.Type == "http" && strings.EqualFold(scheme.Scheme, "bearer"):
		token := secret("")
		return core.Bearer{Input: token.Name}, []core.Need{token}
	case scheme.Type == "http" && strings.EqualFold(scheme.Scheme, "basic"):
		user, password := secret("_USERNAME"), secret("_PASSWORD")
		return core.Basic{Username: user.Name, Password: password.Name}, []core.Need{user, password}
	case scheme.Type == "oauth2" || scheme.Type == "openIdConnect":
		metadata, _ := scheme.Extensions["oauth2MetadataUrl"].(string)
		server, ok := issuer(cmp.Or(scheme.OpenIdConnectUrl, metadata))
		if !ok {
			return nil, nil
		}
		token := secret("")
		token.Authorization = &core.Authorization{Issuer: server, Scopes: scopes}
		return core.Bearer{Input: token.Name}, []core.Need{token}
	}
	return nil, nil
}

// issuer is the issuer identifier of the authorization server whose metadata is at location: [RFC 8414 §3.1] inserts
// /.well-known/oauth-authorization-server between the issuer's host and path, and [OpenID Connect Discovery 1.0 §4]
// appends /.well-known/openid-configuration to the issuer. An issuer is an https URL, as [RFC 8414 §2] requires.
//
// [RFC 8414 §3.1]: https://www.rfc-editor.org/rfc/rfc8414.html#section-3.1
// [OpenID Connect Discovery 1.0 §4]: https://openid.net/specs/openid-connect-discovery-1_0.html#ProviderConfig
// [RFC 8414 §2]: https://www.rfc-editor.org/rfc/rfc8414.html#section-2
func issuer(location string) (string, bool) {
	address, err := url.Parse(location)
	if err != nil || address.Scheme != "https" {
		return "", false
	}
	origin, path := address.Scheme+"://"+address.Host, address.EscapedPath()
	if rest, inserted := strings.CutPrefix(path, "/.well-known/oauth-authorization-server"); inserted && (rest == "" || rest[0] == '/') {
		return origin + rest, true
	}
	rest, appended := strings.CutSuffix(path, "/.well-known/openid-configuration")
	return origin + rest, appended
}

// resultSchema is the type of an operation's result text parsed as JSON: the union of the
// application/json schemas of its [2xx responses], with null when one has no content, since om's
// result then has no text. It is nil for [HEAD], whose responses have no body, when no 2xx response
// carries JSON, when one carries only other media types, and when a schema is a boolean.
//
// [2xx responses]: https://spec.openapis.org/oas/v3.2.0.html#responses-object
// [HEAD]: https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.2
func resultSchema(builder schemaBuilder, method string, op *openapi3.Operation) (map[string]any, error) {
	if method == http.MethodHead {
		return nil, nil
	}
	var union []map[string]any
	nullable, untyped := false, false
	responses := op.Responses.Map()
	for _, status := range slices.Sorted(maps.Keys(responses)) {
		content := responses[status].Value.Content
		switch {
		case !strings.HasPrefix(status, "2"), method == http.MethodGet && onlyStream(content):
			continue
		case len(content) == 0:
			nullable = true
			continue
		case content["application/json"] == nil:
			untyped = true
			continue
		}
		converted, err := builder.convert(content["application/json"].Schema)
		if err != nil {
			return nil, fmt.Errorf("response %s: %w", status, err)
		}
		schema, object := converted.(map[string]any)
		if !object {
			untyped = true
			continue
		}
		if !slices.ContainsFunc(union, func(known map[string]any) bool { return reflect.DeepEqual(known, schema) }) {
			union = append(union, schema)
		}
	}
	if untyped || len(union) == 0 {
		return nil, nil
	}
	if nullable {
		union = append(union, map[string]any{"type": "null"})
	}
	if len(union) > 1 {
		return map[string]any{"anyOf": union}, nil
	}
	return union[0], nil
}
