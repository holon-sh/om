package schema

import (
	"maps"
	"net/url"
	"slices"
	"strings"
)

// schemaObjects, schemaArrays and schemaValues are the keywords that hold subschemas: an object of them, an array of
// them, or one.
var (
	schemaObjects = []string{"properties", "patternProperties", "dependentSchemas", "$defs", "definitions"}
	schemaArrays  = []string{"prefixItems", "allOf", "anyOf", "oneOf"}
	schemaValues  = []string{
		"additionalProperties", "propertyNames", "items", "contains", "not",
		"if", "then", "else", "unevaluatedItems", "unevaluatedProperties", "contentSchema",
	}
	// metaschemaObjects are schemaObjects and dependencies, which the 2020-12 metaschema still checks as an object of
	// subschemas.
	metaschemaObjects = append(slices.Clip(schemaObjects), "dependencies")
)

func Subschemas(fields map[string]any, skip ...string) []any {
	var found []any
	for _, keyword := range schemaObjects {
		if object, ok := fields[keyword].(map[string]any); ok && !slices.Contains(skip, keyword) {
			for _, key := range slices.Sorted(maps.Keys(object)) {
				found = append(found, object[key])
			}
		}
	}
	for _, keyword := range schemaArrays {
		if array, ok := fields[keyword].([]any); ok && !slices.Contains(skip, keyword) {
			found = append(found, array...)
		}
	}
	for _, keyword := range schemaValues {
		if !slices.Contains(skip, keyword) {
			found = append(found, fields[keyword])
		}
	}
	return found
}

// deeper reports whether value, or a subschema of it, sits deeper than levels objects and arrays, counting those on
// the way to it as its location in the schema does.
func deeper(value any, levels int) bool {
	fields, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if levels < 1 {
		return true
	}
	for _, keyword := range metaschemaObjects {
		object, _ := fields[keyword].(map[string]any)
		for _, subschema := range object {
			if deeper(subschema, levels-2) {
				return true
			}
		}
	}
	for _, keyword := range schemaArrays {
		array, _ := fields[keyword].([]any)
		for _, subschema := range array {
			if deeper(subschema, levels-2) {
				return true
			}
		}
	}
	for _, keyword := range schemaValues {
		if deeper(fields[keyword], levels-1) {
			return true
		}
	}
	return false
}

// Definition is the name of the definition that reference, "#/$defs/<name>", points at or into.
func Definition(reference string) string {
	pointer, _ := url.PathUnescape(reference)
	name, _, _ := strings.Cut(strings.TrimPrefix(pointer, "#/$defs/"), "/")
	return name
}

func Reach(definition func(name string) (any, error), schemas ...any) (map[string]any, error) {
	reached := map[string]any{}
	var visit func(any) error
	visit = func(schema any) error {
		fields, ok := schema.(map[string]any)
		if !ok {
			return nil
		}
		if reference, ok := fields["$ref"].(string); ok {
			name := Definition(reference)
			if _, seen := reached[name]; !seen {
				value, err := definition(name)
				if err != nil {
					return err
				}
				reached[name] = value
				if err := visit(value); err != nil {
					return err
				}
			}
		}
		for _, subschema := range Subschemas(fields) {
			if err := visit(subschema); err != nil {
				return err
			}
		}
		return nil
	}
	for _, schema := range schemas {
		if err := visit(schema); err != nil {
			return nil, err
		}
	}
	return reached, nil
}
