package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"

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
	Candidates []Candidate[Operation]
	Events     []Candidate[Subscription]
	// Omitted are the operations the protocol could not compile.
	Omitted []Omission
}

// Candidate is one compiled operation and the inputs it needs.
type Candidate[T any] struct {
	Value T
	Needs []Need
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

// Finish applies, in the draft's order, the rules every protocol shares, which om.Compile documents, and unions the
// OAuth scopes of inputs that name one issuer, so the catalog's JSON is deterministic.
func Finish(draft Draft) (*Catalog, []Input, []Omission, error) {
	inputs := map[string]Need{}
	if err := addInputs(inputs, draft.Inputs...); err != nil {
		return nil, nil, nil, err
	}
	compiler := (&Catalog{Definitions: draft.Definitions}).compiler()
	omitted := slices.Clone(draft.Omitted)
	kept := keep(draft.Candidates, "tool", inputs, &omitted, operationName, compiler.checkOperation)
	events := keep(draft.Events, "event type", inputs, &omitted, subscriptionName, compiler.subscription)
	definitions := compiler.input.definitions
	if len(kept) == 0 && len(events) == 0 {
		err := errors.New("the API has no supported operations")
		if len(omitted) != 0 {
			err = fmt.Errorf("%w (first omission: %s)", err, omitted[0])
		}
		return nil, nil, nil, err
	}
	catalog, needed := &Catalog{Operations: []Operation{}, checked: true, events: events}, []Input{}
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		needed = append(needed, inputs[name].Input)
	}
	var roots []any
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		operation := kept[name]
		catalog.Operations = append(catalog.Operations, operation)
		var input, output any
		listing := operation.Listing()
		json.Unmarshal(listing.InputSchema, &input)
		json.Unmarshal(listing.OutputSchema, &output)
		roots = append(roots, input, output)
	}
	for _, name := range slices.Sorted(maps.Keys(events)) {
		subscription := events[name].Subscription
		catalog.Events = append(catalog.Events, subscription)
		var input, payload any
		listing := subscription.Listing()
		json.Unmarshal(listing.InputSchema, &input)
		json.Unmarshal(listing.PayloadSchema, &payload)
		roots = append(roots, input, payload)
	}
	// compile has already reached every kept tool's definitions, so this cannot fail.
	reached, _ := schema.Reach(func(name string) (any, error) { return definitions[name], nil }, roots...)
	catalog.Definitions = make(map[string]json.RawMessage, len(reached))
	for name := range reached {
		catalog.Definitions[name] = draft.Definitions[name]
	}
	return catalog, needed, omitted, nil
}

func keep[T, C any](candidates []Candidate[T], kind string, inputs map[string]Need, omitted *[]Omission, name func(T) string, compile func(T, string) (C, error)) map[string]C {
	kept, where, tried := map[string]C{}, map[string]string{}, map[string]bool{}
	for i, candidate := range candidates {
		name, id := name(candidate.Value), "candidates/"+strconv.Itoa(i)
		if !tried[name] {
			id, tried[name] = name, true
		}
		compiled, err := compile(candidate.Value, id)
		if existing, taken := where[name]; err == nil && taken {
			err = fmt.Errorf("%s name %q is already used by %s", kind, name, existing)
		}
		if err == nil {
			err = addInputs(inputs, candidate.Needs...)
		}
		if err != nil {
			*omitted = append(*omitted, Omission{candidate.Where, err.Error()})
			continue
		}
		kept[name], where[name] = compiled, candidate.Where
	}
	return kept
}

func CheckInputs(values ...Need) ([]Input, error) {
	inputs := map[string]Need{}
	if err := addInputs(inputs, values...); err != nil {
		return nil, err
	}
	needed := make([]Input, 0, len(inputs))
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		needed = append(needed, inputs[name].Input)
	}
	return needed, nil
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
		} else if exists && (!reflect.DeepEqual(previous.Default, value.Default) || !slices.Equal(previous.Choices, value.Choices)) {
			return fmt.Errorf("%s has another default or choices than elsewhere, for environment variable %s", value.Source, value.Name)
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
