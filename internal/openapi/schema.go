package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3conv"
	"github.com/holon-sh/om/internal/schema"
)

// schemaBuilder converts OpenAPI schemas, adding the components they reference to definitions.
type schemaBuilder struct {
	doc *openapi3.T
	// location and server are where the document came from and the server its operations are sent to.
	location    *url.URL
	server      string
	definitions map[string]any
	added       *[]string
}

func (b schemaBuilder) convert(ref *openapi3.SchemaRef) (any, error) {
	if ref == nil {
		return map[string]any{}, nil
	}
	if b.doc.IsOpenAPI30() {
		openapi3conv.UpgradeSchema(ref.Value)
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
