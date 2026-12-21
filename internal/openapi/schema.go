package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/schema"
)

// schemaBuilder converts OpenAPI schemas, adding the components they reference to definitions.
type schemaBuilder struct {
	doc         *openapi3.T
	location    *url.URL
	server      string
	short       map[string]bool
	issuers     map[string]string
	definitions map[string]any
	added       *[]string
}

func (b schemaBuilder) convert(ref *openapi3.SchemaRef) (any, error) {
	if ref == nil {
		return map[string]any{}, nil
	}
	if ref.Ref != "" && b.doc.IsOpenAPI30() {
		reference, err := b.reference(ref.Ref)
		if err != nil {
			return nil, err
		}
		return map[string]any{"$ref": reference}, nil
	}
	data, err := json.Marshal(ref)
	if err != nil {
		return nil, err
	}
	value, err := schema.Unmarshal(data)
	if err != nil {
		return nil, err
	}
	if fields, ok := value.(map[string]any); ok && fields["$schema"] == nil {
		fields["$schema"] = b.doc.JSONSchemaDialect
	}
	return value, b.normalize(value)
}

func (b schemaBuilder) normalize(value any) error {
	fields, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for _, keyword := range []string{"x-mcp-header", "$recursiveAnchor", "$recursiveRef"} {
		delete(fields, keyword)
	}
	if reference, ok := fields["$ref"].(string); ok {
		reference, err := b.reference(reference)
		if err != nil {
			return err
		}
		if b.doc.IsOpenAPI30() {
			clear(fields)
		}
		fields["$ref"] = reference
	}
	if b.doc.IsOpenAPI30() {
		upgrade(fields)
	}
	for _, keyword := range []string{"$id", "$anchor", "$dynamicRef", "$dynamicAnchor"} {
		if _, exists := fields[keyword]; exists {
			return fmt.Errorf("schema keyword %s changes reference scope and is unsupported", keyword)
		}
	}
	if dialect, ok := fields["$schema"].(string); ok {
		if !supportedDialect(dialect) {
			return fmt.Errorf("schema dialect %s is unsupported", dialect)
		}
		delete(fields, "$schema")
	}
	if pattern, ok := fields["pattern"].(string); ok {
		if _, err := regexp.Compile(pattern); err != nil {
			delete(fields, "pattern")
		}
	}
	for _, subschema := range schema.Subschemas(fields) {
		if err := b.normalize(subschema); err != nil {
			return err
		}
	}
	return nil
}

// upgrade rewrites the keywords of a 3.0 [Schema Object] that 3.1 replaced, as kin-openapi's openapi3conv does.
//
// [Schema Object]: https://spec.openapis.org/oas/v3.0.3.html#schema-object
func upgrade(fields map[string]any) {
	if fields["nullable"] == true {
		switch types := fields["type"].(type) {
		case string:
			fields["type"] = []any{types, "null"}
		case []any:
			if !slices.Contains(types, "null") {
				fields["type"] = append(types, "null")
			}
		}
	}
	delete(fields, "nullable")
	for bound, exclusive := range map[string]string{"minimum": "exclusiveMinimum", "maximum": "exclusiveMaximum"} {
		if fields[exclusive] == true && fields[bound] != nil {
			fields[exclusive] = fields[bound]
			delete(fields, bound)
		} else if _, boolean := fields[exclusive].(bool); boolean {
			delete(fields, exclusive)
		}
	}
	if example, ok := fields["example"]; ok {
		examples, _ := fields["examples"].([]any)
		fields["examples"] = append(examples, example)
		delete(fields, "example")
	}
}

func (b schemaBuilder) reference(reference string) (string, error) {
	const components = "#/components/schemas/"
	pointer, err := url.PathUnescape(reference)
	if err != nil || !strings.HasPrefix(pointer, components) {
		return "", errors.New("schema references must target this document's components.schemas")
	}
	fragment := strings.TrimPrefix(pointer, components)
	name, _, _ := strings.Cut(fragment, "/")
	if b.doc.Components == nil || b.doc.Components.Schemas[name] == nil {
		return "", fmt.Errorf("schema reference targets missing component %q", name)
	}
	if _, exists := b.definitions[name]; !exists {
		mark := len(*b.added)
		*b.added = append(*b.added, name)
		b.definitions[name] = nil
		value, err := b.convert(b.doc.Components.Schemas[name])
		if err != nil {
			for _, added := range (*b.added)[mark:] {
				delete(b.definitions, added)
			}
			*b.added = (*b.added)[:mark]
			return "", err
		}
		b.definitions[name] = value
	}
	return (&url.URL{Fragment: "/$defs/" + fragment}).String(), nil
}

func supportedDialect(dialect string) bool {
	switch dialect {
	case "", "https://json-schema.org/draft/2020-12/schema",
		"https://spec.openapis.org/oas/3.1/dialect/base", "https://spec.openapis.org/oas/3.2/dialect/base":
		return true
	}
	return false
}
