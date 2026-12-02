package core

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/holon-sh/om/internal/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// compiler compiles operations to the tools that serve them, for Finish to check and for Handler to serve.
type compiler struct {
	input, output direction
}

func newCompiler(stored map[string]json.RawMessage) compiler {
	decoded := decode(stored)
	direction := func(base string, result bool) direction {
		return direction{base, result, stored, decoded, map[string]bool{}, schema.NewCompiler()}
	}
	return compiler{direction("urn:om:input", false), direction("urn:om:output", true)}
}

// compile is the tool that serves o. id must be unique among the operations c compiles.
func (c compiler) compile(o Operation, id string) (tool, error) {
	listing, t := o.Listing(), tool{Operation: o}
	if !toolName.MatchString(listing.Name) {
		return tool{}, fmt.Errorf("%q is not an MCP tool name", listing.Name)
	}
	var err error
	if t.input, err = c.input.compile(listing.InputSchema, id); err != nil {
		return tool{}, fmt.Errorf("input schema: %w", err)
	}
	if listing.OutputSchema != nil {
		if t.output, err = c.output.compile(listing.OutputSchema, id); err != nil {
			return tool{}, fmt.Errorf("output schema: %w", err)
		}
	}
	return t, nil
}

// direction compiles schemas of inputs, or of outputs. They share one copy of each definition, a resource of its own,
// so a definition that is not a schema fails only the schemas that reach it.
type direction struct {
	base        string
	result      bool
	stored      map[string]json.RawMessage
	definitions definitions
	// sound are the definitions known to be schemas, as are all those they reach.
	sound    map[string]bool
	compiler *jsonschema.Compiler
}

func (d direction) compile(root json.RawMessage, id string) (*jsonschema.Schema, error) {
	value, err := schema.Unmarshal(root)
	if err != nil {
		return nil, err
	}
	// A listed schema carries every definition it reaches, and the compiler loads only those it validates with.
	reached, err := schema.Reach(d.load, value)
	if err != nil {
		return nil, err
	}
	for name := range reached {
		d.sound[name] = true
	}
	location := d.base + "/" + id
	if err := d.add(location, value); err != nil {
		return nil, err
	}
	return d.compiler.Compile(location)
}

// load is the definition named name, once the compiler has it, or nothing when it is sound.
func (d direction) load(name string) (any, error) {
	if d.sound[name] {
		return nil, nil
	}
	resource, err := d.definitions.member(d.stored, name, d.result)
	if err != nil {
		return nil, err
	}
	location := d.location(name)
	wrapped := map[string]any{"$defs": map[string]any{name: resource}}
	d.rebase(wrapped)
	// A schema that was refused may have added it already.
	_ = d.compiler.AddResource(location, wrapped)
	_, err = d.compiler.Compile(location)
	return d.definitions[name], err
}

func (d direction) add(location string, value any) error {
	d.definitions.prune(value, d.result)
	d.rebase(value)
	return d.compiler.AddResource(location, value)
}

func (d direction) location(definition string) string {
	return d.base + "/$defs/" + url.PathEscape(definition)
}

// rebase points value's references at the resources that hold their definitions.
func (d direction) rebase(value any) {
	fields, ok := value.(map[string]any)
	if !ok {
		return
	}
	if reference, ok := fields["$ref"].(string); ok && strings.HasPrefix(reference, "#/$defs/") {
		fields["$ref"] = d.location(schema.Definition(reference)) + reference
	}
	for _, subschema := range schema.Subschemas(fields) {
		d.rebase(subschema)
	}
}
