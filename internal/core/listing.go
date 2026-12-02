package core

import (
	"bytes"
	"encoding/json"

	"github.com/holon-sh/om/internal/schema"
)

// listing is what tools/list shows of a catalog's schemas, kept as normalized as the catalog. A tool's standalone
// schemas are assembled from it on request, so nothing kept grows with the definitions that tools share.
type listing struct {
	input, output schemas
	// references are the definitions each definition references itself.
	references map[string][]string
}

// schemas are the schemas of every tool's arguments, or of every tool's results.
type schemas struct {
	// forms are each definition as these schemas carry it in $defs: the stored bytes themselves when its direction
	// leaves nothing out of it.
	forms map[string]json.RawMessage
	tools []listedSchema
}

// listedSchema is one tool's schema before the definitions it reaches are attached. With neither a root nor an error
// the tool lists none: it has no output schema, or that is larger than a page of tools/list. Its operation's own schema
// still checks its results, which MCP lets a tool structure [without listing one].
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
func (c *Catalog) standalone(i int) (Tool, error) {
	c.once.Do(func() { c.listing = c.list() })
	t := c.Operations[i].Listing()
	var err error
	if t.InputSchema, err = c.listing.assemble(c.listing.input, i); err != nil {
		return Tool{}, err
	}
	if t.OutputSchema, err = c.listing.assemble(c.listing.output, i); err != nil {
		return Tool{}, err
	}
	return t, nil
}

// assemble is the i-th of the schemas with the definitions it reaches as $defs. The root's members and the forms are
// already as encoding/json writes them, so encoding them undecoded gives the bytes that encoding the schema would.
func (l *listing) assemble(s schemas, i int) (json.RawMessage, error) {
	listed := s.tools[i]
	if listed.err != nil || len(listed.references) == 0 {
		return bytes.Clone(listed.root), listed.err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(listed.root, &members); err != nil {
		return nil, err
	}
	definitions := map[string]json.RawMessage{}
	_ = walk(l.references, listed.references, func(name string) (bool, error) {
		_, carried := definitions[name]
		definitions[name] = s.forms[name]
		return !carried, nil
	})
	fields := make(map[string]any, len(members)+1)
	for name, member := range members {
		fields[name] = member
	}
	fields["$defs"] = definitions
	return json.Marshal(fields)
}

// walk enters each of names and, when enter says it is new, the definitions it references, depth first: the order
// [schema.Reach] meets them in.
func walk(references map[string][]string, names []string, enter func(name string) (bool, error)) error {
	for _, name := range names {
		entered, err := enter(name)
		if err != nil {
			return err
		}
		if entered {
			if err := walk(references, references[name], enter); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Catalog) list() *listing {
	decoded := c.decoded()
	references := make(map[string][]string, len(decoded))
	for name, definition := range decoded {
		references[name] = schema.References(definition)
	}
	direction := func(result bool) *lister {
		return &lister{schemas{map[string]json.RawMessage{}, make([]listedSchema, len(c.Operations))}, c, decoded, references, result}
	}
	input, output := direction(false), direction(true)
	for i, o := range c.Operations {
		t := o.Listing()
		input.tools[i] = input.add(t.InputSchema)
		if t.OutputSchema != nil {
			output.tools[i] = output.add(t.OutputSchema)
		}
	}
	return &listing{input.schemas, output.schemas, references}
}

type lister struct {
	schemas
	catalog    *Catalog
	decoded    definitions
	references map[string][]string
	result     bool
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
	seen := map[string]bool{}
	err = walk(l.references, own, func(name string) (bool, error) {
		if seen[name] {
			return false, nil
		}
		seen[name] = true
		if left -= len(l.catalog.Definitions[name]); l.result && left < 0 {
			return false, nil
		}
		if _, formed := l.forms[name]; !formed {
			definition, err := l.catalog.definition(name)
			if err != nil {
				return false, err
			}
			l.decoded.prune(map[string]any{"$defs": map[string]any{name: definition}}, l.result)
			l.forms[name] = encoded(definition, l.catalog.Definitions[name])
		}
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
