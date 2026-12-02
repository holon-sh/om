package graphql

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
	rule "github.com/vektah/gqlparser/v2/validator/core"
	"github.com/vektah/gqlparser/v2/validator/rules"
)

// This file is om's seam over github.com/vektah/gqlparser/v2, at v2.5.64 or later: the first release that reads
// descriptions on operations, fragments and variable definitions (September 2025), which TestOperations keeps.
// gqlparser parses schemas and executable documents, validates documents with the specification's rules, and prints
// them. What it lacks, om carries here: one operation's own document, and the guards against what its printer drops.

// Source is a GraphQL API and the trusted documents that choose its tools, after om.GraphQL's credential became the
// security every operation sends and the inputs that security reads.
type Source struct {
	Endpoint   string
	Schema     []byte
	Operations map[string][]byte
	Security   core.Security
	Needs      []core.Need
	// Subscriptions says the API delivers subscriptions as GraphQL over SSE, the one transport om reads. Without it a
	// subscription is omitted: nothing in a schema says how, or whether, the endpoint delivers one.
	Subscriptions bool
}

// Draft compiles source: one candidate per named query or mutation, whose tool is named after the operation and
// whose schemas are its variables' and its result's, and one event type per named subscription, whose payload schema
// is the result's. It fails as a whole when the endpoint is not an API server om sends to, when the schema does not
// load, or when an operations file does not parse: those are the author's mistakes, and no tool list is right until
// they are fixed. An operation that parses but cannot be served is omitted with its reason, as operations decides;
// core.Finish then omits one whose name is longer than an MCP tool name allows or is already taken.
//
// The draft's title is the endpoint's host, and its description the schema's. Its version is empty: a schema declares
// none, and every host that needs one substitutes its own. Its server is the endpoint, so it has no inputs of its own.
func Draft(source Source) (core.Draft, error) {
	server, err := Endpoint(source.Endpoint)
	if err != nil {
		return core.Draft{}, err
	}
	api, err := parseSchema(source.Schema)
	if err != nil {
		return core.Draft{}, fmt.Errorf("GraphQL schema: %w", err)
	}
	kept, omitted, err := operations(api, source.Operations, source.Subscriptions)
	if err != nil {
		return core.Draft{}, err
	}
	draft := core.Draft{
		// The description is cloned so the model does not keep the whole SDL alive: gqlparser returns a description
		// without escapes as a slice of its input.
		Title: server.Host, Description: strings.Clone(api.Description), Server: server.String(),
		Inputs: source.Needs, Definitions: map[string]json.RawMessage{}, Omitted: omitted,
	}
	for _, o := range kept {
		input, definitions := variablesSchema(api, o.definition)
		for name, definition := range definitions {
			draft.Definitions[name] = json.RawMessage(marshal(definition))
		}
		tool := core.Tool{
			Name: o.definition.Name, Description: describe(o.definition),
			InputSchema: json.RawMessage(marshal(input)), OutputSchema: json.RawMessage(marshal(resultSchema(api, o.definition))),
		}
		if o.definition.Operation == ast.Subscription {
			draft.Events = append(draft.Events, core.Candidate[core.Subscription]{
				Value: Subscription{
					EventType: core.EventType{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema, PayloadSchema: tool.OutputSchema},
					Document:  o.document, Security: source.Security,
				},
				Where: label(o.definition),
			})
			continue
		}
		draft.Candidates = append(draft.Candidates, core.Candidate[core.Operation]{
			Value: Operation{Tool: tool, Document: o.document, Security: source.Security},
			Where: label(o.definition),
		})
	}
	return draft, nil
}

// Endpoint is raw as the server of a model: an API server om sends to, with a lowercase host. It has no server
// variables, so it is a plain URL a host may replace.
func Endpoint(raw string) (*url.URL, error) {
	address, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid GraphQL endpoint URL")
	}
	address.Host = strings.ToLower(address.Host)
	if err := core.CheckServer(address, address.Hostname()); err != nil {
		return nil, fmt.Errorf("GraphQL endpoint %w", err)
	}
	return address, nil
}

// parseSchema reads schema as SDL, or as the JSON of an introspection result, which om.Introspect fetches: a JSON
// object, where SDL never begins with "{".
func parseSchema(schema []byte) (*ast.Schema, error) {
	switch trimmed := bytes.TrimSpace(schema); {
	case len(trimmed) == 0:
		return nil, errors.New("it is empty")
	case trimmed[0] == '{':
		return buildSchema(schema)
	default:
		return loadSchema(schema)
	}
}

// loadSchema reads a schema's SDL. https://spec.graphql.org/September2025/#sec-Type-System
func loadSchema(sdl []byte) (*ast.Schema, error) {
	document, err := parser.ParseSchema(&ast.Source{Name: "schema", Input: string(sdl)})
	if err != nil {
		return nil, err
	}
	return validSchema(document)
}

// validSchema is the schema document declares, with the specification's built-in scalars and directives (including
// @oneOf and @specifiedBy) and the introspection types. What document repeats from gqlparser's prelude is dropped: a
// type of the same name and kind, and a directive of the same name. SDL printed from an introspection result often
// declares the built-in scalars, and an introspection result lists every built-in type, but gqlparser refuses a type
// declared twice; and it keeps the last declaration of a directive, so an older server's @deprecated, without the
// locations deprecated arguments and input fields need, would replace the specification's.
//
// The schema is validated as the specification's type system rules say, except those gqlparser does not check: a
// @oneOf input object's fields may be non-null or have defaults. The API is the authority on its own schema, and om's
// schemas for such an input object are still well-formed.
func validSchema(document *ast.SchemaDocument) (*ast.Schema, error) {
	prelude := validator.PreludeDocument()
	document.Definitions = slices.DeleteFunc(document.Definitions, func(definition *ast.Definition) bool {
		builtIn := prelude.Definitions.ForName(definition.Name)
		return builtIn != nil && builtIn.Kind == definition.Kind
	})
	document.Directives = slices.DeleteFunc(document.Directives, func(directive *ast.DirectiveDefinition) bool {
		return prelude.Directives.ForName(directive.Name) != nil
	})
	prelude.Merge(document)
	return validator.ValidateSchemaDocument(prelude)
}

// operation is one named operation of the trusted documents that om can serve: it passed the specification's
// validation against the schema as its own document, which is exactly what om sends.
// https://spec.graphql.org/September2025/#sec-Validation
type operation struct {
	// definition is the operation after validation, so each Field's Definition and ObjectDefinition, each
	// FragmentSpread's Definition (the fragments of its own document), each VariableDefinition's Definition and each
	// Value's ExpectedType are set. Its descriptions are the author's. No other operation shares any node of it.
	definition *ast.OperationDefinition
	// document is the text om sends: definition and the fragments it spreads, by name, printed without descriptions.
	// The specification lets a client remove them, an API on an older edition would reject them, and printing makes
	// the stored model deterministic. https://spec.graphql.org/September2025/#sec-Descriptions
	document string
}

// operations reads the trusted documents, files by name, and returns the operations om can serve, in file name order
// and then source order, with the reasons for the others. It fails when a file does not parse, which includes a type
// system definition in an operations file, or when two files define a fragment of one name.
//
// Each file is parsed on its own, and fragments are shared across files by name, as GraphQL clients treat a project's
// documents. An unused fragment is not an error: om validates each operation's own document.
//
// An operation is omitted when:
//
//   - it has no name, which its tool or event type needs;
//   - it is a subscription, and subscriptions is false: the API is not known to deliver its events in a way om reads;
//   - it, or a fragment it spreads, uses @defer or @stream, whose incremental responses are not one result;
//   - a variable definition carries a directive, which gqlparser's printer drops (vektah/gqlparser#540), so the
//     document om would send is not the one the author wrote;
//   - its document fails the specification's validation against schema, by the rules of validation. @stream is not
//     in gqlparser's prelude, so it would fail here as an unknown directive, were it not omitted first.
func operations(schema *ast.Schema, files map[string][]byte, subscriptions bool) ([]operation, []core.Omission, error) {
	var candidates ast.OperationList
	fragments := map[string]*ast.FragmentDefinition{}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		document, err := parser.ParseQuery(&ast.Source{Name: file, Input: string(files[file])})
		if err != nil {
			return nil, nil, err
		}
		for _, fragment := range document.Fragments {
			if len(fragment.VariableDefinition) != 0 {
				// gqlparser reads them, as a proposal for a later edition; the specification's FragmentDefinition has
				// none, and gqlparser neither validates nor prints them. https://spec.graphql.org/September2025/#FragmentDefinition
				return nil, nil, fmt.Errorf("%s:%d:%d: fragment %s declares variables, which GraphQL does not allow",
					file, fragment.Position.Line, fragment.Position.Column, fragment.Name)
			}
			if previous := fragments[fragment.Name]; previous != nil {
				return nil, nil, fmt.Errorf("fragment %s is defined in both %s and %s", fragment.Name, previous.Position.Src.Name, file)
			}
			fragments[fragment.Name] = fragment
		}
		candidates = append(candidates, document.Operations...)
	}
	var kept []operation
	var omitted []core.Omission
	for _, definition := range candidates {
		where := label(definition)
		spread, incremental := reach(definition.SelectionSet, fragments)
		var reason string
		switch {
		case definition.Name == "":
			reason = "an operation needs a name to be a tool or an event type"
		case definition.Operation == ast.Subscription && !subscriptions:
			reason = "the API is not declared to deliver subscriptions over GraphQL over SSE, the one way om reads them"
		case incremental != "":
			reason = "@" + incremental + " delivers a result incrementally, in parts om does not assemble"
		case slices.ContainsFunc(definition.VariableDefinitions, func(v *ast.VariableDefinition) bool { return len(v.Directives) != 0 }):
			reason = "om cannot yet send a directive on a variable definition (vektah/gqlparser#540)"
		}
		if reason != "" {
			omitted = append(omitted, core.Omission{Operation: where, Reason: reason})
			continue
		}
		// Validation writes what it resolves into the nodes it walks, and a fragment's values point at the variable
		// definitions of the operation last validated. So each operation is validated as a parse of its own document,
		// exactly as om sends it, which no other operation shares. That text has no descriptions, so the author's are
		// copied back onto the operation and its variables from the source.
		var text strings.Builder
		formatter.NewFormatter(&text, formatter.WithoutDescription()).FormatQueryDocument(&ast.QueryDocument{
			Operations: ast.OperationList{definition}, Fragments: spread,
		})
		document := text.String()
		own, err := parser.ParseQuery(&ast.Source{Name: definition.Position.Src.Name, Input: document})
		if err != nil {
			return nil, nil, fmt.Errorf("%s: om's print of the operation does not parse: %w", where, err)
		}
		if invalid := validator.ValidateWithRules(schema, own, validation); len(invalid) != 0 {
			reasons := make([]string, len(invalid))
			for i, e := range invalid {
				reasons[i] = e.Message
			}
			omitted = append(omitted, core.Omission{Operation: where, Reason: strings.Join(reasons, " ")})
			continue
		}
		validated := own.Operations[0]
		validated.Description = definition.Description
		for _, variable := range validated.VariableDefinitions {
			variable.Description = definition.VariableDefinitions.ForName(variable.Variable).Description
		}
		kept = append(kept, operation{definition: validated, document: document})
	}
	return kept, omitted, nil
}

// label names definition in an omission or a compile error: "query Viewer", or "viewer.graphql: anonymous query".
func label(definition *ast.OperationDefinition) string {
	if definition.Name == "" {
		return definition.Position.Src.Name + ": anonymous " + string(definition.Operation)
	}
	return string(definition.Operation) + " " + definition.Name
}

// reach is the fragments set spreads, directly or through other fragments, sorted by name, and the first of @defer
// and @stream on any field, inline fragment or fragment spread it reaches. Each fragment is walked once, so a spread
// cycle, which validation then refuses, ends. A spread of a fragment no file defines is left to validation too.
func reach(set ast.SelectionSet, fragments map[string]*ast.FragmentDefinition) (ast.FragmentDefinitionList, string) {
	spread := map[string]*ast.FragmentDefinition{}
	incremental := ""
	visit := func(directives ast.DirectiveList) {
		for _, name := range []string{"defer", "stream"} {
			if incremental == "" && directives.ForName(name) != nil {
				incremental = name
			}
		}
	}
	var walk func(ast.SelectionSet)
	walk = func(set ast.SelectionSet) {
		for _, selection := range set {
			switch selection := selection.(type) {
			case *ast.Field:
				visit(selection.Directives)
				walk(selection.SelectionSet)
			case *ast.InlineFragment:
				visit(selection.Directives)
				walk(selection.SelectionSet)
			case *ast.FragmentSpread:
				visit(selection.Directives)
				if fragment := fragments[selection.Name]; fragment != nil && spread[selection.Name] == nil {
					spread[selection.Name] = fragment
					walk(fragment.SelectionSet)
				}
			}
		}
	}
	walk(set)
	return slices.SortedFunc(maps.Values(spread), func(a, b *ast.FragmentDefinition) int { return strings.Compare(a.Name, b.Name) }), incremental
}

// validation is the specification's validation rules: gqlparser's, with singleRootField in place of its
// SingleFieldSubscriptions, and intRange, the one part of Values of Correct Type it skips.
// https://spec.graphql.org/September2025/#sec-Values-of-Correct-Type
var validation = func() *rules.Rules {
	all := rules.NewDefaultRules()
	all.ReplaceRule(rules.SingleFieldSubscriptionsRule.Name, singleRootField)
	all.AddRule("IntRange", intRange)
	return all
}()

// singleRootField is the specification's Single Root Field rule: a subscription selects exactly one root field, which
// is not an introspection field, and the request's variables cannot change which. gqlparser's SingleFieldSubscriptions
// (v2.5.64) checks it only in part: it counts root fields by name where the rule counts response names, so two aliases
// of one field pass, and it lets @skip or @include leave a root field out. Root fields are collected as the rule's
// CollectSubscriptionFields collects them; a fragment whose type does not apply is left to the rules that refuse it.
// https://spec.graphql.org/September2025/#sec-Single-Root-Field
func singleRootField(observers *rule.Events, addError rule.AddErrFunc) {
	observers.OnOperation(func(walker *rule.Walker, operation *ast.OperationDefinition) {
		if operation.Operation != ast.Subscription || walker.Schema.Subscription == nil {
			return
		}
		responseNames, visited := map[string]bool{}, map[string]bool{}
		var collect func(ast.SelectionSet)
		collect = func(set ast.SelectionSet) {
			for _, selection := range set {
				var directives ast.DirectiveList
				switch selection := selection.(type) {
				case *ast.Field:
					directives = selection.Directives
					if strings.HasPrefix(selection.Name, "__") {
						addError(rule.Message("Subscription %q must not select an introspection top level field.", operation.Name), rule.At(selection.Position))
					}
					responseNames[selection.Alias] = true
				case *ast.InlineFragment:
					directives = selection.Directives
					collect(selection.SelectionSet)
				case *ast.FragmentSpread:
					directives = selection.Directives
					if fragment := selection.Definition; fragment != nil && !visited[fragment.Name] {
						visited[fragment.Name] = true
						collect(fragment.SelectionSet)
					}
				}
				for _, name := range []string{"skip", "include"} {
					if directive := directives.ForName(name); directive != nil {
						addError(rule.Message("Subscription %q must not use @%s on its top level selections.", operation.Name, name), rule.At(directive.Position))
					}
				}
			}
		}
		collect(operation.SelectionSet)
		if len(responseNames) > 1 {
			addError(rule.Message("Subscription %q must select only one top level field.", operation.Name), rule.At(operation.Position))
		}
	})
}

// intRange refuses an Int literal outside 32 bits, which gqlparser's ValuesOfCorrectType accepts and an API rejects
// at every call. https://spec.graphql.org/September2025/#sec-Int
func intRange(observers *rule.Events, addError rule.AddErrFunc) {
	observers.OnValue(func(_ *rule.Walker, value *ast.Value) {
		if value.Kind != ast.IntValue || value.ExpectedType == nil || value.ExpectedType.Name() != "Int" {
			return
		}
		if _, err := strconv.ParseInt(value.Raw, 10, 32); err != nil {
			addError(rule.Message("Int cannot represent non 32-bit signed integer value: %s", value.Raw), rule.At(value.Position))
		}
	})
}

// partialResult ends every tool's description. Many hosts give the model the structured result alone, so the
// description and the output schema are the only places that say what errors beside data means.
const partialResult = "A result may be partial: errors then lists each path where data is null, and why."

// describe is the tool's description of a validated operation: its own description, the string before it in the
// document (https://spec.graphql.org/September2025/#sec-Descriptions). Without one, it lists each root field the
// operation selects by its schema coordinate (https://spec.graphql.org/September2025/#sec-Schema-Coordinates) and the
// schema's description of it, so the agent still reads what the schema says:
//
//	Query.viewer: The currently authenticated user.
//
// Meta-fields such as __typename are left out: names that begin with "__" are the introspection system's, and say
// nothing of what the tool does (https://spec.graphql.org/September2025/#sec-Names). Either way the
// description ends with partialResult.
func describe(definition *ast.OperationDefinition) string {
	if definition.Description != "" {
		return definition.Description + "\n\n" + partialResult
	}
	var lines []string
	seenFragments := make(map[*ast.FragmentDefinition]bool)
	var walk func(ast.SelectionSet)
	walk = func(set ast.SelectionSet) {
		for _, selection := range set {
			switch selection := selection.(type) {
			case *ast.Field:
				if strings.HasPrefix(selection.Name, "__") {
					continue
				}
				line := selection.ObjectDefinition.Name + "." + selection.Name
				if selection.Definition.Description != "" {
					line += ": " + selection.Definition.Description
				}
				if !slices.Contains(lines, line) {
					lines = append(lines, line)
				}
			case *ast.InlineFragment:
				walk(selection.SelectionSet)
			case *ast.FragmentSpread:
				if fragment := selection.Definition; !seenFragments[fragment] {
					seenFragments[fragment] = true
					walk(fragment.SelectionSet)
				}
			}
		}
	}
	walk(definition.SelectionSet)
	return strings.Join(append(lines, "", partialResult), "\n")
}
