package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/holon-sh/om/internal/schema"
)

// Draft is what a protocol package compiles its source to, before core decides which operations every host can serve.
type Draft struct {
	// Title, Version and Description identify the API, as the MCP server's implementation.
	Title, Version, Description string
	// Server is the URL template operations are sent to. Its {name} variables are among Inputs, each with a Default.
	Server string
	// Inputs are the values the whole API needs, such as server variables.
	Inputs []Need
	// Definitions are the shared schemas any candidate may reference as "#/$defs/<Name>". Finish keeps those the kept
	// tools reach.
	Definitions map[string]json.RawMessage
	// Candidates are the operations the protocol could compile, in the protocol's source order.
	Candidates []Candidate
	// Omitted are the operations the protocol could not compile.
	Omitted []Omission
}

// Candidate is one compiled operation and the inputs it needs.
type Candidate struct {
	Operation Operation
	Needs     []Need
	// Where names the operation in an omission, such as "GET /widgets".
	Where string
}

// Need is an input and where in the source it comes from, which names it when two sources claim one input name.
type Need struct {
	Input
	Source string
}

// Omission is an operation a model leaves out, and why.
type Omission struct {
	Operation string
	Reason    string
}

func (o Omission) String() string { return o.Operation + ": " + o.Reason }

// Finish decides the catalog every host serves the same way. In the draft's order, it leaves out each candidate whose
// name is not an MCP tool name or is already taken, whose schemas do not compile against the definitions, or whose
// inputs claim an input name another source holds; it unions the OAuth scopes of inputs that name one issuer. It sorts
// the kept operations and inputs by name and keeps only the definitions the kept tools reach, so the catalog's JSON is
// deterministic. It fails when no operation is left.
func Finish(draft Draft) (Catalog, []Omission, error) {
	inputs := map[string]Need{}
	if err := addInputs(inputs, draft.Inputs...); err != nil {
		return Catalog{}, nil, err
	}
	compiler := schema.Compiler{}
	candidates := Catalog{Definitions: draft.Definitions}
	kept := map[string]Candidate{}
	omitted := slices.Clone(draft.Omitted)
	for _, candidate := range draft.Candidates {
		name := candidate.Operation.Listing().Name
		err := candidates.check(compiler, candidate.Operation)
		if existing, taken := kept[name]; err == nil && taken {
			err = fmt.Errorf("tool name %q is already used by %s", name, existing.Where)
		}
		if err == nil {
			err = addInputs(inputs, candidate.Needs...)
		}
		if err != nil {
			omitted = append(omitted, Omission{candidate.Where, err.Error()})
			continue
		}
		kept[name] = candidate
	}
	if len(kept) == 0 {
		err := errors.New("the API has no supported operations")
		if len(omitted) != 0 {
			err = fmt.Errorf("%w (first omission: %s)", err, omitted[0])
		}
		return Catalog{}, nil, err
	}
	catalog := Catalog{Server: draft.Server, Inputs: []Input{}}
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		catalog.Inputs = append(catalog.Inputs, inputs[name].Input)
	}
	var roots []any
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		operation := kept[name].Operation
		catalog.Operations = append(catalog.Operations, operation)
		var input, output any
		listing := operation.Listing()
		json.Unmarshal(listing.InputSchema, &input)
		json.Unmarshal(listing.OutputSchema, &output)
		roots = append(roots, input, output)
	}
	// check has already reached every kept tool's definitions, so this cannot fail.
	reached, _ := schema.Reach(candidates.definition, roots...)
	catalog.Definitions = make(map[string]json.RawMessage, len(reached))
	for name := range reached {
		catalog.Definitions[name] = draft.Definitions[name]
	}
	return catalog, omitted, nil
}

func (c Catalog) check(compiler schema.Compiler, operation Operation) error {
	if name := operation.Listing().Name; !toolName.MatchString(name) {
		return fmt.Errorf("%q is not an MCP tool name", name)
	}
	tool, err := c.standalone(operation)
	if err != nil {
		return err
	}
	if _, err := compiler.Compile(tool.InputSchema); err != nil {
		return fmt.Errorf("input schema: %w", err)
	}
	if tool.OutputSchema != nil {
		if _, err := compiler.Compile(tool.OutputSchema); err != nil {
			return fmt.Errorf("output schema: %w", err)
		}
	}
	return nil
}

func addInputs(inputs map[string]Need, values ...Need) error {
	claimed := map[string]Need{}
	for _, value := range values {
		previous, exists := inputs[value.Name]
		if !exists {
			previous, exists = claimed[value.Name]
		}
		if exists && previous.Source != value.Source {
			return fmt.Errorf("%s and %s both map to environment variable %s", previous.Source, value.Source, value.Name)
		}
		if value.Authorization != nil {
			var held []string
			if exists && previous.Authorization != nil {
				held = previous.Authorization.Scopes
			}
			value.Authorization = &Authorization{Issuer: value.Authorization.Issuer, Scopes: union(held, value.Authorization.Scopes)}
		}
		claimed[value.Name] = value
	}
	maps.Copy(inputs, claimed)
	return nil
}

// union is the sorted set of every string in sets.
func union(sets ...[]string) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(sets...))))
}
