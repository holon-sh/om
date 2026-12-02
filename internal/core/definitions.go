package core

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/go-openapi/jsonpointer"
	"github.com/holon-sh/om/internal/schema"
)

func (c *Catalog) definition(name string) (any, error) {
	definition, err := schema.Unmarshal(c.Definitions[name])
	if err != nil {
		return nil, fmt.Errorf("definition %q: %w", name, err)
	}
	return definition, nil
}

type definitions map[string]any

// decoded are the catalog's definitions, which the references of a schema being pruned resolve in. One that does not
// decode is refused where a schema reaches it.
func (c *Catalog) decoded() definitions {
	decoded := definitions{}
	for name := range c.Definitions {
		decoded[name], _ = c.definition(name)
	}
	return decoded
}

func (d definitions) prune(root any, result bool) {
	if result {
		d.leaveOut(root, "writeOnly")
		return
	}
	fields, _ := root.(map[string]any)
	for _, argument := range schema.Subschemas(fields) {
		d.leaveOut(argument, "readOnly")
	}
}

func (d definitions) leaveOut(value any, absent string) {
	fields, ok := value.(map[string]any)
	if !ok {
		return
	}
	if required, ok := fields["required"].([]any); ok {
		fields["required"] = slices.DeleteFunc(required, func(name any) bool {
			return d.applies(fields, func(object map[string]any) bool {
				properties, _ := object["properties"].(map[string]any)
				key, _ := name.(string)
				return d.applies(properties[key], func(property map[string]any) bool {
					return property[absent] == true
				}, map[string]bool{})
			}, map[string]bool{})
		})
	}
	for _, subschema := range schema.Subschemas(fields, "not", "if", "propertyNames") {
		d.leaveOut(subschema, absent)
	}
}

func (d definitions) applies(value any, test func(map[string]any) bool, seen map[string]bool) bool {
	fields, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if test(fields) {
		return true
	}
	if reference, ok := fields["$ref"].(string); ok && !seen[reference] {
		seen[reference] = true
		if d.applies(d.target(reference), test, seen) {
			return true
		}
	}
	branches, _ := fields["allOf"].([]any)
	return slices.ContainsFunc(branches, func(branch any) bool { return d.applies(branch, test, seen) })
}

func (d definitions) target(reference string) any {
	pointer, _ := url.PathUnescape(strings.TrimPrefix(reference, "#/$defs"))
	parsed, _ := jsonpointer.New(pointer)
	target, _, _ := parsed.Get(d)
	return target
}
