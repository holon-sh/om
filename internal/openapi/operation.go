package openapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/rest"
)

func resolveServer(servers openapi3.Servers, location *url.URL) (string, []core.Need, error) {
	server := &openapi3.Server{URL: "/"}
	if len(servers) != 0 {
		server = servers[0]
	}
	return rest.ResolveServer(server.URL, func(name string) (core.Input, bool) {
		v := server.Variables[name]
		if v == nil {
			return core.Input{}, false
		}
		return core.Input{Default: &v.Default, Choices: v.Enum}, true
	}, location)
}

func operationServer(item *openapi3.PathItem, op *openapi3.Operation, location *url.URL, document string) (string, []core.Need, error) {
	servers := item.Servers
	if op.Servers != nil && len(*op.Servers) != 0 {
		servers = *op.Servers
	}
	if len(servers) == 0 {
		return "", nil, nil
	}
	server, inputs, err := resolveServer(servers, location)
	if server == document {
		server = ""
	}
	return server, inputs, err
}

func compileOperation(builder schemaBuilder, item *openapi3.PathItem, op *openapi3.Operation, method, path string, ignored ...string) (rest.Operation, []core.Need, error) {
	// A path key begins with a forward slash, as core.Request requires:
	// https://spec.openapis.org/oas/v3.2.0.html#paths-object
	if !strings.HasPrefix(path, "/") {
		return rest.Operation{}, nil, errors.New(`the path does not begin with "/"`)
	}
	if !core.SendableMethod(method) {
		return rest.Operation{}, nil, fmt.Errorf("HTTP method %s is unsupported", method)
	}
	server, variables, err := operationServer(item, op, builder.location, builder.server)
	if err != nil {
		return rest.Operation{}, nil, err
	}
	auth, inputs, err := compileSecurity(builder, op)
	if err != nil {
		return rest.Operation{}, nil, err
	}
	inputs = append(inputs, variables...)
	tool := rest.Operation{
		Tool:   core.Tool{Name: rest.ToolName(op.OperationID, method, path), Title: op.Summary, Description: cmp.Or(op.Description, op.Summary)},
		Server: server, Method: method, Path: path, Security: auth,
	}
	var args rest.Args
	for _, param := range effectiveParameters(item, op) {
		if param.In == openapi3.ParameterInHeader && rest.IgnoreHeader(param.Name, ignored...) {
			continue
		}
		style, err := compileStyle(param)
		if err != nil {
			return rest.Operation{}, nil, err
		}
		shape, err := builder.convert(param.Schema)
		if err != nil {
			return rest.Operation{}, nil, fmt.Errorf("parameter %q: %w", param.Name, err)
		}
		parameter, err := args.Parameter(param.Name, style, shape, param.Description, param.Required)
		if err != nil {
			return rest.Operation{}, nil, err
		}
		tool.Parameters = append(tool.Parameters, parameter)
	}
	// A GET or HEAD request body has no defined meaning, so a client SHOULD NOT send one unless the origin server has
	// said it has a purpose. An optional body is left out; a required one is that statement, and is sent.
	// https://spec.openapis.org/oas/v3.2.0.html#operation-request-body
	// https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.1
	if op.RequestBody != nil && (op.RequestBody.Value.Required || method != http.MethodGet && method != http.MethodHead) {
		body := op.RequestBody.Value
		in, content := pickContent(body.Content, 5)
		switch {
		case content == nil:
			return rest.Operation{}, nil, fmt.Errorf("request body media type %s is unsupported (only %s, *+json, %s, %s, text/* and raw binary are)", strings.Join(slices.Sorted(maps.Keys(body.Content)), ", "), rest.JSON, rest.Form, rest.Multipart)
		case (in == rest.Form || in == rest.Multipart) && fieldless(content.Schema):
		default:
			schema, parts := content.Schema, map[string]rest.Location{}
			switch {
			case in == rest.Multipart:
				schema, parts = multipartSchema(schema, content.Encoding)
			case !rest.IsJSON(in) && in != rest.Form && !rest.Textual(in):
				schema = encoded(schema, in)
			}
			shape, err := builder.convert(schema)
			if err != nil {
				return rest.Operation{}, nil, fmt.Errorf("request body: %w", err)
			}
			if err := args.Add("body", shape, body.Description, body.Required); err != nil {
				return rest.Operation{}, nil, err
			}
			if tool.Body = in == rest.JSON; !tool.Body {
				var fields map[string]rest.Style
				if in == rest.Form || in == rest.Multipart {
					if fields, err = compileFields(in, content.Encoding, parts); err != nil {
						return rest.Operation{}, nil, err
					}
				}
				tool.Parameters = append(tool.Parameters, rest.Parameter{Name: "body", Style: rest.Style{In: in}, Fields: fields})
			}
		}
	}
	result, texts, err := resultSchema(builder, method, op)
	tool.Text = texts
	if err != nil {
		return rest.Operation{}, nil, err
	}
	tool.InputSchema, err = args.Marshal()
	if err == nil && result != nil {
		tool.OutputSchema, err = json.Marshal(result)
	}
	return tool, inputs, err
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

// styles are the styles om sends in each location, besides deepObject in a query.
// https://spec.openapis.org/oas/v3.2.0.html#style-values
var styles = map[rest.Location]string{
	rest.Path: openapi3.SerializationSimple, rest.Header: openapi3.SerializationSimple,
	rest.Query: openapi3.SerializationForm, rest.Cookie: openapi3.SerializationForm,
}

func compileStyle(p *openapi3.Parameter) (rest.Style, error) {
	in := rest.Location(p.In)
	serialization, err := p.SerializationMethod()
	switch {
	case err != nil:
		return rest.Style{}, err
	case len(p.Content) != 0:
		return rest.Style{}, fmt.Errorf("%s parameter %q is described by content, which is unsupported", in, p.Name)
	case in == rest.Header && !core.SendableHeader(p.Name):
		return rest.Style{}, fmt.Errorf("header parameter %q cannot be sent", p.Name)
	case serialization.Style == styles[in]:
		return rest.Style{In: in, Explode: serialization.Explode}, nil
	case in == rest.Query && serialization.Style == openapi3.SerializationDeepObject && serialization.Explode:
		return rest.Style{In: rest.DeepObject, Explode: true}, nil
	}
	return rest.Style{}, fmt.Errorf("%s parameter %q uses style %s, which is unsupported", in, p.Name, serialization.Style)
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

func pickContent(content openapi3.Content, maxRank int) (rest.Location, *openapi3.MediaType) {
	var chosen rest.Location
	var media *openapi3.MediaType
	best := maxRank + 1
	for _, key := range slices.Sorted(maps.Keys(content)) {
		parsed, _, err := mime.ParseMediaType(key)
		if err != nil || content[key] == nil {
			continue
		}
		in := rest.Location(parsed)
		if r := rank(content[key], in, best); r >= 0 && r < best {
			chosen, media, best = in, content[key], r
		}
	}
	return chosen, media
}

// rank orders the media types om sends a request body as: application/json, then a concrete +json type
// ([RFC 6839 §3.1]), then a form, then a multipart form, then a text type, then a type whose schema is raw binary, and
// is -1 for any other. A media range such as text/* names no type to send:
// https://spec.openapis.org/oas/v3.2.0.html#media-types
//
// [RFC 6839 §3.1]: https://www.rfc-editor.org/rfc/rfc6839.html#section-3.1
func rank(media *openapi3.MediaType, in rest.Location, limit int) int {
	switch {
	case in == rest.JSON:
		return 0
	case rest.IsJSON(in):
		return 1
	case limit <= 2:
		return -1
	case in == rest.Form:
		return 2
	case in == rest.Multipart:
		return 3
	case !rest.Concrete(in):
		return -1
	case rest.Textual(in):
		return 4
	case limit > 5 && raw(media.Schema):
		return 5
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
	if schema.Value == nil {
		return false
	}
	value := schema.Value
	return value.Type.Is("string") && value.Format == "binary" || value.ContentEncoding == "" && value.IsEmpty()
}

// encoded is schema as the base64 string that carries raw binary of media type in in a JSON argument:
// https://spec.openapis.org/oas/v3.2.0.html#working-with-binary-data
func encoded(schema *openapi3.SchemaRef, in rest.Location) *openapi3.SchemaRef {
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
func compileFields(bodyIn rest.Location, encodings openapi3.Encodings, parts map[string]rest.Location) (map[string]rest.Style, error) {
	fields := map[string]rest.Style{}
	for name, in := range parts {
		if !rest.Concrete(in) {
			return nil, fmt.Errorf("request body property %q is binary of content type %s, which is not one media type", name, in)
		}
		fields[name] = rest.Style{In: in}
	}
	for _, name := range slices.Sorted(maps.Keys(encodings)) {
		encoding := cmp.Or(encodings[name], &openapi3.Encoding{})
		media, _, _ := mime.ParseMediaType(encoding.ContentType)
		switch in := rest.Location(media); {
		case encoding.Style != "" || encoding.Explode != nil || encoding.AllowReserved:
			style, err := compileStyle(&openapi3.Parameter{Name: name, In: openapi3.ParameterInQuery, Style: encoding.Style, Explode: encoding.Explode})
			if err != nil {
				return nil, fmt.Errorf("request body property %q uses style %s, which is unsupported", name, encoding.Style)
			}
			fields[name] = style
		case parts[name] != "":
		case rest.IsJSON(in):
			if bodyIn == rest.Form {
				in = rest.JSON
			}
			fields[name] = rest.Style{In: in}
		case in == rest.Text:
			fields[name] = rest.Style{In: in}
		case encoding.ContentType != "":
			return nil, fmt.Errorf("request body property %q has content type %s, which is unsupported (only %s, *+json and %s are)", name, encoding.ContentType, rest.JSON, rest.Text)
		}
	}
	return fields, nil
}

// multipartSchema is a multipart form's schema with each property whose schema is raw binary, or an array of it, as the
// base64 that carries it (when its media type is neither JSON nor text/*), and the media type each such part is sent
// as: its contentType, by [default] application/octet-stream.
//
// [default]: https://spec.openapis.org/oas/v3.2.0.html#encoding-content-type
func multipartSchema(schema *openapi3.SchemaRef, encodings openapi3.Encodings) (*openapi3.SchemaRef, map[string]rest.Location) {
	parts := map[string]rest.Location{}
	if schema == nil {
		return nil, parts
	}
	form := *schema.Value
	form.Properties = maps.Clone(form.Properties)
	partSchema := func(prop *openapi3.SchemaRef, in rest.Location) *openapi3.SchemaRef {
		value := *prop.Value
		switch {
		case rest.IsJSON(in):
			value.Type, value.Format = nil, ""
		case rest.Textual(in):
			value.Type, value.Format = &openapi3.Types{"string"}, ""
		default:
			return encoded(prop, in)
		}
		return &openapi3.SchemaRef{Value: &value}
	}
	for name, property := range form.Properties {
		in := rest.Location("application/octet-stream")
		if encoding := encodings[name]; encoding != nil && encoding.ContentType != "" {
			if media, _, err := mime.ParseMediaType(encoding.ContentType); err == nil {
				in = rest.Location(media)
			} else {
				in = rest.Location(encoding.ContentType)
			}
		}
		switch items := property.Value.Items; {
		case raw(property):
			form.Properties[name] = partSchema(property, in)
		case property.Value.Type.Is("array") && items != nil && raw(items):
			array := *property.Value
			array.Items = partSchema(items, in)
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

func compileSecurity(builder schemaBuilder, op *openapi3.Operation) (core.Security, []core.Need, error) {
	doc := builder.doc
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
			value, needed := compileScheme(name, ref.Value, requirement[name], builder.short[name], builder.issuers[name])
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
func compileScheme(name string, scheme *openapi3.SecurityScheme, scopes []string, short bool, discovered string) (core.Credential, []core.Need) {
	cred, needs := credential(name, scheme, short)
	if scheme.Type == "oauth2" || scheme.Type == "openIdConnect" {
		metadata, _ := scheme.Extensions["oauth2MetadataUrl"].(string)
		server := cmp.Or(discovered, issuer(cmp.Or(scheme.OpenIdConnectUrl, metadata)))
		if server == "" {
			return nil, nil
		}
		needs[0].Authorization = &core.Authorization{Issuer: server, Scopes: scopes}
	}
	return cred, needs
}

func credential(name string, scheme *openapi3.SecurityScheme, short bool) (core.Credential, []core.Need) {
	switch {
	case scheme.Type == "apiKey":
		return rest.APIKey(name, scheme.In, scheme.Name, short)
	case scheme.Type == "http" && strings.EqualFold(scheme.Scheme, "bearer"), scheme.Type == "oauth2", scheme.Type == "openIdConnect":
		return rest.Bearer(name, short)
	case scheme.Type == "http" && strings.EqualFold(scheme.Scheme, "basic"):
		return rest.Basic(name, short)
	}
	return nil, nil
}

func shortSchemes(doc *openapi3.T) map[string]bool {
	if doc.Components == nil {
		return nil
	}
	sources := map[string]string{}
	servers := slices.Clone(doc.Servers)
	for _, item := range doc.Paths.Map() {
		servers = append(servers, item.Servers...)
		for _, op := range item.Operations() {
			if op.Servers != nil {
				servers = append(servers, *op.Servers...)
			}
		}
	}
	for _, server := range servers {
		for name := range server.Variables {
			sources[core.EnvName(name)] = ""
		}
	}
	for key, ref := range doc.Components.SecuritySchemes {
		_, long := credential(key, ref.Value, false)
		_, short := credential(key, ref.Value, true)
		for _, need := range append(long, short...) {
			if source, taken := sources[need.Name]; taken && source != need.Source {
				need.Source = ""
			}
			sources[need.Name] = need.Source
		}
	}
	short := map[string]bool{}
	for key, ref := range doc.Components.SecuritySchemes {
		_, needs := credential(key, ref.Value, true)
		short[key] = !slices.ContainsFunc(needs, func(need core.Need) bool { return sources[need.Name] != need.Source })
	}
	return short
}

// issuer is the issuer identifier of the authorization server whose metadata is at location: [RFC 8414 §3.1] inserts
// /.well-known/oauth-authorization-server between the issuer's host and path, and [OpenID Connect Discovery 1.0 §4]
// appends /.well-known/openid-configuration to the issuer. An issuer is an https URL, as [RFC 8414 §2] requires.
//
// [RFC 8414 §3.1]: https://www.rfc-editor.org/rfc/rfc8414.html#section-3.1
// [OpenID Connect Discovery 1.0 §4]: https://openid.net/specs/openid-connect-discovery-1_0.html#ProviderConfig
// [RFC 8414 §2]: https://www.rfc-editor.org/rfc/rfc8414.html#section-2
func issuer(location string) string {
	address, err := url.Parse(location)
	if err != nil || address.Scheme != "https" {
		return ""
	}
	origin, path := address.Scheme+"://"+address.Host, address.EscapedPath()
	if suffix, inserted := strings.CutPrefix(path, "/.well-known/oauth-authorization-server"); inserted && (suffix == "" || suffix[0] == '/') {
		return origin + suffix
	}
	if suffix, appended := strings.CutSuffix(path, "/.well-known/openid-configuration"); appended {
		return origin + suffix
	}
	return ""
}

// resultSchema is the type of an operation's result: the union of the JSON schemas (application/json or concrete +json
// per [RFC 6839 §3.1]) of its [2xx responses], with null when one has no content, since om's result then has no text,
// and with the string schemas of each concrete text media type that every 2xx response listing it describes as a string
// om can convert. Such a media type is one of texts, and its answer is that string. It is nil for [HEAD], whose
// responses have no body, when no 2xx response carries JSON, when one carries only other media types, and when a schema
// is a boolean.
//
// [RFC 6839 §3.1]: https://www.rfc-editor.org/rfc/rfc6839.html#section-3.1
// [2xx responses]: https://spec.openapis.org/oas/v3.2.0.html#responses-object
// [HEAD]: https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.2
func resultSchema(builder schemaBuilder, method string, op *openapi3.Operation) (result map[string]any, texts []rest.Location, err error) {
	if method == http.MethodHead {
		return nil, nil, nil
	}
	var union []map[string]any
	add := func(schema map[string]any) {
		if !slices.ContainsFunc(union, func(known map[string]any) bool { return reflect.DeepEqual(known, schema) }) {
			union = append(union, schema)
		}
	}
	nullable, untyped := false, false
	described, excluded := map[rest.Location][]map[string]any{}, map[rest.Location]bool{}
	responses := op.Responses.Map()
	for _, status := range slices.Sorted(maps.Keys(responses)) {
		content := responses[status].Value.Content
		switch {
		case !strings.HasPrefix(status, "2"), method == http.MethodGet && onlyStream(content):
			continue
		case len(content) == 0:
			nullable = true
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(content)) {
			media, _, _ := mime.ParseMediaType(key)
			in, representation := rest.Location(media), content[key]
			if !rest.Textual(in) || !rest.Concrete(in) {
				continue
			}
			var text map[string]any
			if representation != nil && representation.Schema != nil && representation.Schema.Value.Type.Is("string") {
				if converted, err := builder.convert(representation.Schema); err == nil {
					text, _ = converted.(map[string]any)
				}
			}
			if text == nil {
				excluded[in] = true
				continue
			}
			described[in] = append(described[in], text)
		}
		_, media := pickContent(content, 1)
		if media == nil {
			untyped = true
			continue
		}
		converted, err := builder.convert(media.Schema)
		if err != nil {
			return nil, nil, fmt.Errorf("response %s: %w", status, err)
		}
		schema, object := converted.(map[string]any)
		if !object {
			untyped = true
			continue
		}
		add(schema)
	}
	if untyped || len(union) == 0 {
		return nil, nil, nil
	}
	for _, in := range slices.Sorted(maps.Keys(described)) {
		if !excluded[in] {
			texts = append(texts, in)
			for _, schema := range described[in] {
				add(schema)
			}
		}
	}
	if nullable {
		union = append(union, map[string]any{"type": "null"})
	}
	if len(union) > 1 {
		return map[string]any{"anyOf": union}, texts, nil
	}
	return union[0], texts, nil
}

var genericEvent = map[string]any{
	"type":     "object",
	"required": []any{"data"},
	"properties": map[string]any{
		"data":  map[string]any{"type": "string"},
		"event": map[string]any{"type": "string"},
		"id":    map[string]any{"type": "string"},
	},
}

func eventStream(builder schemaBuilder, item *openapi3.PathItem, op *openapi3.Operation, method, path string) (event *rest.Subscription, isTool bool, needs []core.Need, err error) {
	var payload any
	responses := op.Responses.Map()
	for _, status := range slices.Sorted(maps.Keys(responses)) {
		content := responses[status].Value.Content
		if !strings.HasPrefix(status, "2") {
			continue
		}
		isTool = isTool || len(content) != 0 && !onlyStream(content)
		media := content[core.EventStream]
		if media == nil {
			continue
		}
		var itemSchema any = genericEvent
		if media.ItemSchema != nil {
			if itemSchema, err = builder.convert(media.ItemSchema); err != nil {
				return nil, false, nil, fmt.Errorf("response %s: %w", status, err)
			}
		}
		if payload != nil && !reflect.DeepEqual(payload, itemSchema) {
			return nil, false, nil, fmt.Errorf("response %s describes another event stream than an earlier 2xx response", status)
		}
		payload = itemSchema
	}
	if payload == nil {
		return nil, true, nil, nil
	}
	sent, needs, err := compileOperation(builder, item, op, method, path, "last-event-id")
	if err != nil {
		return nil, false, nil, err
	}
	payloadSchema, err := json.Marshal(payload)
	return &rest.Subscription{
		EventType: core.EventType{Name: sent.Name, Description: sent.Description, InputSchema: sent.InputSchema, PayloadSchema: payloadSchema},
		Server:    sent.Server, Path: path, Parameters: sent.Parameters, Security: sent.Security,
	}, isTool, needs, err
}

func onlyStream(content openapi3.Content) bool {
	return len(content) == 1 && content[core.EventStream] != nil
}
