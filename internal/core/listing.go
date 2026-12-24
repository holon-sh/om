package core

import (
	"bytes"
	"encoding/json"

	"github.com/holon-sh/om/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// listing is what tools/list and events/list show of a catalog's schemas, kept as normalized as the catalog. A tool's or
// event type's standalone schemas are assembled from it on request, so nothing kept grows with the definitions they
// share.
type listing struct {
	input, output schemas
	// references are the definitions each definition references itself.
	references map[string][]string
}

// schemas are the schemas of every tool's arguments and then every event type's, or of every tool's results and then
// every event type's payloads.
type schemas struct {
	// forms are each definition as these schemas carry it in $defs: the stored bytes themselves when its direction
	// leaves nothing out of it.
	forms  map[string]json.RawMessage
	listed []listedSchema
}

// listedSchema is one schema before the definitions it reaches are attached. With neither a root nor an error a tool
// lists none: it has no output schema, or that is larger than a page of tools/list. Its operation's own schema still
// checks its results, which MCP lets a tool structure [without listing one].
//
// [without listing one]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools#structured-content
type listedSchema struct {
	root       json.RawMessage
	references []string
	err        error
}

// standalone is the catalog's i-th operation as a tool whose schemas carry the definitions they reach as local $defs,
// pruned for their direction: readOnly properties are not required of arguments, writeOnly properties are not required
// of results.
func (c *Catalog) standalone(i int) (*mcp.Tool, int, error) {
	o := c.Operations[i]
	t := o.Listing()
	var err error
	if t.InputSchema, t.OutputSchema, err = c.schemas(i); err != nil {
		return nil, 0, err
	}
	tool := &mcp.Tool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema, Annotations: o.Annotations()}
	if t.OutputSchema != nil {
		tool.OutputSchema = t.OutputSchema
	}
	return tool, len(t.Name) + len(t.Title) + len(t.Description) + len(t.InputSchema) + len(t.OutputSchema), nil
}

// schemas are the i-th of the catalog's operations and then its event types' standalone schemas, pruned as standalone
// says.
func (c *Catalog) schemas(i int) (input, output json.RawMessage, err error) {
	c.once.Do(func() { c.listing = c.list() })
	if input, err = c.listing.assemble(c.listing.input, i); err != nil {
		return nil, nil, err
	}
	output, err = c.listing.assemble(c.listing.output, i)
	return input, output, err
}

// assemble is the i-th of the schemas with the definitions it reaches as $defs. The root's members and the forms are
// already as encoding/json writes them, so encoding them undecoded gives the bytes that encoding the schema would.
func (l *listing) assemble(s schemas, i int) (json.RawMessage, error) {
	listed := s.listed[i]
	if listed.err != nil || len(listed.references) == 0 {
		return bytes.Clone(listed.root), listed.err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(listed.root, &members); err != nil {
		return nil, err
	}
	definitions := map[string]json.RawMessage{}
	_ = walk(l.references, listed.references, func(name string) (bool, error) {
		definitions[name] = s.forms[name]
		return true, nil
	})
	defs, err := json.Marshal(definitions)
	if err != nil {
		return nil, err
	}
	members["$defs"] = defs
	return json.Marshal(members)
}

// walk enters each unseen name and, when visit returns true, the definitions it references, depth first: the order
// [schema.Reach] meets them in.
func walk(references map[string][]string, names []string, visit func(name string) (bool, error)) error {
	seen := map[string]bool{}
	var step func([]string) error
	step = func(names []string) error {
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true
			if deeper, err := visit(name); err != nil {
				return err
			} else if deeper {
				if err := step(references[name]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return step(names)
}

func (c *Catalog) list() *listing {
	decoded := c.decoded()
	references := make(map[string][]string, len(decoded))
	for name, definition := range decoded {
		references[name] = schema.References(definition)
	}
	direction := func(result bool) *lister {
		return &lister{schemas{map[string]json.RawMessage{}, make([]listedSchema, len(c.Operations)+len(c.Events))}, c, decoded, references, result, false}
	}
	input, output := direction(false), direction(true)
	for i, o := range c.Operations {
		t := o.Listing()
		input.listed[i] = input.add(t.InputSchema)
		if t.OutputSchema != nil {
			output.listed[i] = output.add(t.OutputSchema)
		}
	}
	for i, s := range c.Events {
		e := s.Listing()
		input.listed[len(c.Operations)+i] = input.add(e.InputSchema)
		output.listed[len(c.Operations)+i] = output.add(e.PayloadSchema)
	}
	return &listing{input.schemas, output.schemas, references}
}

type lister struct {
	schemas
	catalog    *Catalog
	decoded    definitions
	references map[string][]string
	result     bool
	// failed is whether a walk ended in an error, so that a form no longer implies one for each definition it reaches.
	failed bool
}

// add is root as listed. It makes the forms of the definitions root reaches.
func (l *lister) add(root json.RawMessage) listedSchema {
	value, err := schema.Unmarshal(root)
	if err != nil {
		return listedSchema{err: err}
	}
	own := schema.References(value)
	// A page counts a result's root and the definitions it reaches as the model stores them, in the order a walk meets
	// them. Past a page it is not listed, and the walk decodes nothing more.
	left := pageBytes - len(root)
	err = walk(l.references, own, func(name string) (bool, error) {
		if left -= len(l.catalog.Definitions[name]); l.result && left < 0 {
			return false, nil
		}
		// An earlier walk of arguments formed all that a formed definition reaches. One of results counts it again.
		if _, formed := l.forms[name]; formed {
			return l.result || l.failed, nil
		}
		definition, err := l.catalog.definition(name)
		if err != nil {
			l.failed = true
			return false, err
		}
		l.decoded.prune(map[string]any{"$defs": map[string]any{name: definition}}, l.result)
		l.forms[name] = encoded(definition, l.catalog.Definitions[name])
		return true, nil
	})
	if err != nil || l.result && left < 0 {
		return listedSchema{err: err}
	}
	l.decoded.prune(value, l.result)
	return listedSchema{root: encoded(value, root), references: own}
}

// encoded is value as tools/list writes it, or stored itself when those are the same bytes.
func encoded(value any, stored json.RawMessage) json.RawMessage {
	written, _ := json.Marshal(value)
	if bytes.Equal(written, stored) {
		return stored
	}
	return written
}
