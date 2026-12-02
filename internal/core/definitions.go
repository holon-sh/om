package core

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/go-openapi/jsonpointer"
	"github.com/holon-sh/om/internal/schema"
)

func definition(stored map[string]json.RawMessage, name string) (any, error) {
	definition, err := schema.Unmarshal(stored[name])
	if err != nil {
		return nil, fmt.Errorf("definition %q: %w", name, err)
	}
	return definition, nil
}

type definitions map[string]any

// decode is every stored definition that decodes, by name.
func decode(stored map[string]json.RawMessage) definitions {
	decoded := definitions{}
	for name := range stored {
		if value, err := definition(stored, name); err == nil {
			decoded[name] = value
		}
	}
	return decoded
}

// absent is the keyword of the properties a direction does not send: readOnly properties are not required of
// arguments, writeOnly properties are not required of results.
func absent(result bool) string {
	if result {
		return "writeOnly"
	}
	return "readOnly"
}

// member is the stored definition named name as a schema of its direction carries it in $defs, decoded anew so that d,
// which resolves its references, stays as stored. The validator and tools/list both take a definition from here, so
// a listed schema requires what its validator requires.
func (d definitions) member(stored map[string]json.RawMessage, name string, result bool) (any, error) {
	value, err := definition(stored, name)
	if err != nil {
		return nil, err
	}
	d.leaveOut(value, absent(result))
	return value, nil
}

func (d definitions) prune(root any, result bool) {
	if result {
		d.leaveOut(root, absent(result))
		return
	}
	fields, _ := root.(map[string]any)
	for _, argument := range schema.Subschemas(fields) {
		d.leaveOut(argument, absent(result))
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
