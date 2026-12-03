package schema

import (
	"maps"
	"net/url"
	"slices"
	"strings"
)

func Subschemas(fields map[string]any, skip ...string) []any {
	var found []any
	for _, keyword := range []string{"properties", "patternProperties", "dependentSchemas", "$defs", "definitions"} {
		if object, ok := fields[keyword].(map[string]any); ok && !slices.Contains(skip, keyword) {
			for _, key := range slices.Sorted(maps.Keys(object)) {
				found = append(found, object[key])
			}
		}
	}
	for _, keyword := range []string{"prefixItems", "allOf", "anyOf", "oneOf"} {
		if array, ok := fields[keyword].([]any); ok && !slices.Contains(skip, keyword) {
			found = append(found, array...)
		}
	}
	for _, keyword := range []string{
		"additionalProperties", "propertyNames", "items", "contains", "not",
		"if", "then", "else", "unevaluatedItems", "unevaluatedProperties", "contentSchema",
	} {
		if value := fields[keyword]; value != nil && !slices.Contains(skip, keyword) {
			found = append(found, value)
		}
	}
	return found
}

// Definition is the name of the definition that reference, "#/$defs/<name>", points at or into.
func Definition(reference string) string {
	pointer, _ := url.PathUnescape(reference)
	name, _, _ := strings.Cut(strings.TrimPrefix(pointer, "#/$defs/"), "/")
	return name
}

// References are the names of the definitions the schemas reference themselves, in the order Reach meets them.
func References(schemas ...any) []string {
	var names []string
	// Reach does not walk a definition it is given nothing for.
	_, _ = Reach(func(name string) (any, error) {
		names = append(names, name)
		return nil, nil
	}, schemas...)
	return names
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
