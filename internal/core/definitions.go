package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/go-openapi/jsonpointer"
	"github.com/holon-sh/om/internal/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// standalone is the operation's tool with each schema carrying the definitions it reaches as local $defs, pruned for
// its direction: readOnly properties are not required of arguments, writeOnly properties are not required of results.
func (c Catalog) standalone(o Operation) (Tool, error) {
	t := o.Listing()
	var err error
	if t.InputSchema, err = c.expand(t.InputSchema, false); err != nil {
		return Tool{}, err
	}
	if t.OutputSchema != nil {
		if t.OutputSchema, err = c.expand(t.OutputSchema, true); err != nil {
			return Tool{}, err
		}
	}
	return t, nil
}

func (c Catalog) expand(root json.RawMessage, result bool) (json.RawMessage, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(root))
	if err != nil {
		return nil, err
	}
	reached, err := schema.Reach(c.definition, value)
	if err != nil {
		return nil, err
	}
	if fields, ok := value.(map[string]any); ok && len(reached) != 0 {
		fields["$defs"] = reached
	}
	definitions(reached).prune(value, result)
	return json.Marshal(value)
}

func (c Catalog) definition(name string) (any, error) {
	definition, err := jsonschema.UnmarshalJSON(bytes.NewReader(c.Definitions[name]))
	if err != nil {
		return nil, fmt.Errorf("definition %q: %w", name, err)
	}
	return definition, nil
}

type definitions map[string]any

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

func rebase(value any, base string) {
	fields, ok := value.(map[string]any)
	if !ok {
		return
	}
	if reference, ok := fields["$ref"].(string); ok && strings.HasPrefix(reference, "#/$defs/") {
		fields["$ref"] = base + reference
	}
	for _, subschema := range schema.Subschemas(fields) {
		rebase(subschema, base)
	}
}

func (d definitions) target(reference string) any {
	pointer, _ := url.PathUnescape(strings.TrimPrefix(reference, "#/$defs"))
	parsed, _ := jsonpointer.New(pointer)
	target, _, _ := parsed.Get(d)
	return target
}
