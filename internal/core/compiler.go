package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/holon-sh/om/internal/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// compiler compiles operations to the tools that serve them: in Finish, which keeps those it checks, or in Handler for a
// decoded model.
type compiler struct {
	input, output direction
}

func (c *Catalog) compiler() compiler {
	decoded := c.decoded()
	direction := func(base string, result bool) direction {
		return direction{base, result, c, decoded, map[string]bool{}, schema.NewCompiler()}
	}
	return compiler{direction("urn:om:input", false), direction("urn:om:output", true)}
}

// compiled is the catalog's tools and event types: those [Finish] compiled, or, for a decoded model, compiled now.
func (c *Catalog) compiled() (map[string]tool, map[string]eventType, error) {
	if c.tools != nil {
		return c.tools, c.events, nil
	}
	compiler := c.compiler()
	tools, err := compileEach(c.Operations, "tool", operationName, compiler.compile)
	if err != nil {
		return nil, nil, err
	}
	events, err := compileEach(c.Events, "event type", subscriptionName, compiler.subscription)
	return tools, events, err
}

func operationName(o Operation) string { return o.Listing().Name }

func subscriptionName(s Subscription) string { return s.Listing().Name }

// compile is the tool that serves o. id must be unique among the operations c compiles.
func (c compiler) compile(o Operation, id string) (tool, error) {
	listing := o.Listing()
	input, output, err := c.schemas(listing.Name, id, listing.InputSchema, "output", listing.OutputSchema)
	return tool{o, input, output}, err
}

func (c compiler) subscription(s Subscription, id string) (eventType, error) {
	listing := s.Listing()
	if listing.PayloadSchema == nil {
		return eventType{}, errors.New("no payload schema")
	}
	input, payload, err := c.schemas(listing.Name, "events/"+id, listing.InputSchema, "payload", listing.PayloadSchema)
	return eventType{s, input, payload}, err
}

func (c compiler) schemas(name, id string, input json.RawMessage, result string, output json.RawMessage) (in, out *jsonschema.Schema, err error) {
	if !toolName.MatchString(name) {
		return nil, nil, fmt.Errorf("%q is not an MCP tool name", name)
	}
	if in, err = c.input.compile(input, id); err != nil {
		return nil, nil, fmt.Errorf("input schema: %w", err)
	}
	if output != nil {
		if out, err = c.output.compile(output, id); err != nil {
			return nil, nil, fmt.Errorf("%s schema: %w", result, err)
		}
	}
	return in, out, nil
}

// direction compiles schemas of inputs, or of outputs. They share one copy of each definition, a resource of its own,
// so a definition that is not a schema fails only the schemas that reach it.
type direction struct {
	base        string
	result      bool
	catalog     *Catalog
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
	if !d.result {
		if fields, ok := value.(map[string]any); !ok || fields["type"] != "object" {
			return nil, errors.New(`input schema must have type "object"`)
		}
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
	resource, err := d.catalog.definition(name)
	if err != nil {
		return nil, err
	}
	location := d.location(name)
	// A schema that was refused may have added it already.
	_ = d.add(location, map[string]any{"$defs": map[string]any{name: resource}})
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
