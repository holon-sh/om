package core

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/holon-sh/om/internal/schema"
)

// listing is what tools/list shows of a catalog's schemas, kept as normalized as the catalog: each definition once per
// direction, in the form a standalone schema carries it, each definition's own references, and each tool's schema as
// its root. A standalone schema is assembled from these when one is asked for. Nothing here grows with what tools
// share: GitHub's expanded tools are 9.5 MB against 0.8 MB of definitions, and tools that all reach one chain of
// definitions would hold a name for each tool and definition.
//
// A listing is a function of the catalog's definitions and operations alone, and nothing writes to it once
// [Catalog.list] returns.
type listing struct {
	// input and output are every tool's schemas as its arguments and its results are listed.
	input, output schemas
	// references are the definitions each definition references itself.
	references map[string][]string
	// positions are where each named tool is among the operations, the first when a decoded model repeats a name.
	positions map[string]int
}

// schemas are one direction's schemas of every tool of a catalog.
type schemas struct {
	// forms are each definition as this direction's schemas carry it in $defs, which does not depend on the tool that
	// reaches it. A form is the stored definition itself when leaving nothing out of it leaves its bytes as they are.
	forms map[string]json.RawMessage
	// tools are each operation's schema, by the operation's index.
	tools []listedSchema
}

// listedSchema is one schema of one tool as tools/list shows it, before its definitions are attached. With neither a
// root nor an error the tool lists none: its operation has no output schema, or that is larger than a page of
// tools/list with the definitions it reaches. An operation's own schema still checks its results, which MCP lets a tool
// structure [without listing one].
//
// [without listing one]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools#structured-content
type listedSchema struct {
	// root is the stored root with nothing its direction leaves out, and without $defs when it reaches definitions.
	root json.RawMessage
	// references are the definitions the root references itself. Listed, it carries those and all they reach.
	references []string
	// err is why a decoded model's schema cannot be listed: it, or a definition it reaches, does not decode.
	err error
}

// standalone is the catalog's i-th operation as tools/list shows it, each schema carrying the definitions it reaches
// as local $defs. Its schemas are the caller's own bytes.
func (c *Catalog) standalone(i int) (Tool, error) {
	l, t := c.listing(), c.operations[i].Listing()
	var err error
	if t.InputSchema, err = l.assemble(l.input, i); err != nil {
		return Tool{}, err
	}
	if t.OutputSchema, err = l.assemble(l.output, i); err != nil {
		return Tool{}, err
	}
	return t, nil
}

// assemble is the i-th tool's schema among s with the definitions it reaches as $defs. It decodes no definition: the
// root's members and the forms are already as encoding/json writes them, so encoding them as they are gives the bytes
// that encoding the whole decoded schema would.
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

// walk enters each of names and, when enter says it is new, the definitions it references, depth first, which is the
// order [schema.Reach] meets them in. It stops at the first error.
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

// list derives the catalog's listing in one pass over its operations.
func (c *Catalog) list() *listing {
	decoded := decode(c.definitions)
	l := &listing{references: make(map[string][]string, len(decoded)), positions: make(map[string]int, len(c.operations))}
	for name, definition := range decoded {
		l.references[name] = schema.References(definition)
	}
	input := lister{c.definitions, decoded, l.references, false, map[string]json.RawMessage{}}
	output := lister{c.definitions, decoded, l.references, true, map[string]json.RawMessage{}}
	l.input = schemas{input.forms, make([]listedSchema, len(c.operations))}
	l.output = schemas{output.forms, make([]listedSchema, len(c.operations))}
	for i, o := range c.operations {
		t := o.Listing()
		if _, listed := l.positions[t.Name]; !listed {
			l.positions[t.Name] = i
		}
		l.input.tools[i] = input.add(t.InputSchema)
		if t.OutputSchema != nil {
			l.output.tools[i] = output.add(t.OutputSchema)
		}
	}
	return l
}

// lister derives one direction's schemas while list runs.
type lister struct {
	stored map[string]json.RawMessage
	// definitions are the catalog's definitions as stored, which a pruned schema's references resolve in.
	definitions definitions
	references  map[string][]string
	// result is whether these are the schemas of results, which leave out one larger than a page.
	result bool
	forms  map[string]json.RawMessage
}

// errLarge stops the walk of a result that is larger than a page.
var errLarge = errors.New("larger than a page")

// add is root as listed, making the forms of the definitions it reaches.
func (l lister) add(root json.RawMessage) listedSchema {
	value, err := schema.Unmarshal(root)
	if err != nil {
		return listedSchema{err: err}
	}
	own := schema.References(value)
	// A page counts the root and each definition it reaches as the model stores them, in the order a walk meets them:
	// a result larger than a page is not listed, even when a definition the walk has yet to meet does not decode.
	left := pageBytes - len(root)
	seen := map[string]bool{}
	err = walk(l.references, own, func(name string) (bool, error) {
		if seen[name] {
			return false, nil
		}
		seen[name] = true
		if left -= len(l.stored[name]); l.result && left < 0 {
			return false, errLarge
		}
		if _, formed := l.forms[name]; !formed {
			member, err := l.definitions.member(l.stored, name, l.result)
			if err != nil {
				return false, err
			}
			l.forms[name] = encoded(member, l.stored[name])
		}
		return true, nil
	})
	switch {
	case l.result && left < 0:
		return listedSchema{}
	case err != nil:
		return listedSchema{err: err}
	}
	if fields, ok := value.(map[string]any); ok && len(own) != 0 {
		delete(fields, "$defs")
	}
	l.definitions.prune(value, l.result)
	return listedSchema{root: encoded(value, root), references: own}
}

// encoded is value as tools/list writes it, or stored itself when those are the same bytes, as they are for a schema
// of a compiled model that nothing is left out of.
func encoded(value any, stored json.RawMessage) json.RawMessage {
	written, _ := json.Marshal(value)
	if bytes.Equal(written, stored) {
		return stored
	}
	return written
}
