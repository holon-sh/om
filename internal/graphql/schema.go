package graphql

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
)

// This file is om's mapping from GraphQL types to JSON Schema 2020-12. No specification defines one, so om owns it,
// and every rule below is one place to change. It follows the specification's input coercion and result coercion:
// https://spec.graphql.org/September2025/#sec-Scalars
//
// Each function takes an operation that passed validation against api, and trusts the definitions validation sets on
// its nodes, such as FragmentSpread.Definition. Field collection alone reads each field's definition from the object
// type it collects for, whose field may return a narrower type than the interface's it implements.

// variablesSchema is a tool's input schema, from the variables of operation, and the definitions it references as
// "#/$defs/<Name>": the input objects and enums its variables reach, by type name.
//
// The schema is an object with one property per variable, closed, so the validated arguments are the variables
// verbatim. A variable is required when it is non-null and has no default. A variable with a default is optional and
// not nullable: omitting it gives the default, and an explicit null would bypass it, which an agent rarely means
// (https://spec.graphql.org/September2025/#sec-Coercing-Variable-Values). A variable's description is its own
// (September 2025 allows one on a variable definition); without one, when every use passes it to one argument, it is
// that argument's description, so the agent reads what the schema says the value means.
func variablesSchema(api *ast.Schema, operation *ast.OperationDefinition) (schema, definitions map[string]any) {
	inputs := inputSchemas{api: api, definitions: map[string]any{}}
	arguments := passedTo(operation)
	properties := map[string]any{}
	required := []any{}
	for _, variable := range operation.VariableDefinitions {
		var property map[string]any
		if variable.DefaultValue != nil {
			property = inputs.schema(nonNull(variable.Type))
			property["default"] = literal(variable.DefaultValue)
		} else {
			property = inputs.schema(variable.Type)
			if variable.Type.NonNull {
				required = append(required, variable.Variable)
			}
		}
		setDescription(property, cmp.Or(variable.Description, arguments[variable.Variable]))
		properties[variable.Variable] = property
	}
	return closed(properties, required), inputs.definitions
}

// inputSchemas builds the schemas of values an agent sends, adding each input object and enum they reach to
// definitions. Input objects and enums are definitions because input objects may recurse and both are shared across
// operations.
type inputSchemas struct {
	api         *ast.Schema
	definitions map[string]any
}

// schema is the schema of a value of type t:
//
//   - a scalar: scalarSchema;
//   - an enum: {"$ref": "#/$defs/<Enum>"}, a string enum of every value;
//   - an input object: {"$ref": "#/$defs/<Input>"}, a closed object whose non-null fields without defaults are
//     required; a OneOf input object is a closed object with exactly one property, none of them null
//     (https://spec.graphql.org/September2025/#sec-OneOf-Input-Objects);
//   - a list: an array. Input coercion also accepts a lone item for a list, but om asks for the array, so the
//     schema has one shape;
//   - nullable: the type or null.
//
// The returned map is the caller's to add keywords to.
func (b inputSchemas) schema(t *ast.Type) map[string]any {
	return typeSchema(b.api, t, b.named)
}

func (b inputSchemas) named(definition *ast.Definition) map[string]any {
	if definition.Kind != ast.Enum && definition.Kind != ast.InputObject {
		return scalarSchema(definition, true)
	}
	if _, defined := b.definitions[definition.Name]; !defined {
		// Claim the name before building, so an input object that reaches itself refers to the definition being built.
		b.definitions[definition.Name] = nil
		var schema map[string]any
		if definition.Kind == ast.Enum {
			schema = map[string]any{"type": "string", "enum": enumValues(definition)}
		} else {
			schema = b.object(definition)
		}
		setDescription(schema, definition.Description)
		b.definitions[definition.Name] = schema
	}
	return map[string]any{"$ref": "#/$defs/" + definition.Name}
}

func (b inputSchemas) object(definition *ast.Definition) map[string]any {
	oneOf := definition.Directives.ForName("oneOf") != nil
	properties := map[string]any{}
	required := []any{}
	for _, field := range definition.Fields {
		var property map[string]any
		if oneOf {
			property = b.schema(nonNull(field.Type))
		} else {
			property = b.schema(field.Type)
			if field.DefaultValue != nil {
				property["default"] = literal(field.DefaultValue)
			} else if field.Type.NonNull {
				required = append(required, field.Name)
			}
		}
		setDescription(property, field.Description)
		properties[field.Name] = property
	}
	schema := closed(properties, required)
	if oneOf {
		schema["minProperties"], schema["maxProperties"] = 1, 1
	}
	return schema
}

// passedTo is, for each variable that every use in operation passes to one argument, that argument's description.
// A use inside a list or an input object passes the variable to no argument.
func passedTo(operation *ast.OperationDefinition) map[string]string {
	// only is the one argument every use so far passes a variable to, or nil when there is none.
	only := map[string]*ast.ArgumentDefinition{}
	var value func(*ast.Value, *ast.ArgumentDefinition)
	value = func(v *ast.Value, argument *ast.ArgumentDefinition) {
		if v.Kind == ast.Variable {
			if previous, seen := only[v.Raw]; seen && previous != argument {
				argument = nil
			}
			only[v.Raw] = argument
		}
		for _, child := range v.Children {
			value(child.Value, nil)
		}
	}
	arguments := func(given ast.ArgumentList, declared ast.ArgumentDefinitionList) {
		for _, argument := range given {
			value(argument.Value, declared.ForName(argument.Name))
		}
	}
	directives := func(list ast.DirectiveList) {
		for _, directive := range list {
			arguments(directive.Arguments, directive.Definition.Arguments)
		}
	}
	var selections func(ast.SelectionSet)
	selections = func(set ast.SelectionSet) {
		for _, selection := range set {
			switch selection := selection.(type) {
			case *ast.Field:
				directives(selection.Directives)
				arguments(selection.Arguments, selection.Definition.Arguments)
				selections(selection.SelectionSet)
			case *ast.InlineFragment:
				directives(selection.Directives)
				selections(selection.SelectionSet)
			case *ast.FragmentSpread:
				directives(selection.Directives)
				// Validation forbids fragment cycles, so the walk ends.
				selections(selection.Definition.SelectionSet)
			}
		}
	}
	directives(operation.Directives)
	selections(operation.SelectionSet)
	descriptions := map[string]string{}
	for variable, argument := range only {
		if argument != nil {
			descriptions[variable] = argument.Description
		}
	}
	return descriptions
}

// rootType is the object type operation selects on.
func rootType(api *ast.Schema, operation *ast.OperationDefinition) *ast.Definition {
	if operation.Operation == ast.Mutation {
		return api.Mutation
	}
	return api.Query
}

// scalarSchema is the schema of a scalar value: the built-in scalars by builtinScalar; a custom scalar by what its
// @specifiedBy URL says when om knows the URL (specifiedScalars), otherwise {} with the scalar's description, since
// a custom scalar's coercion is the API's own (https://spec.graphql.org/September2025/#sec-Scalars.Custom-Scalars).
func scalarSchema(definition *ast.Definition, input bool) map[string]any {
	if schema := builtinScalar(definition.Name, input); schema != nil {
		return schema
	}
	if specifiedBy := definition.Directives.ForName("specifiedBy"); specifiedBy != nil {
		if schema, known := specifiedScalar(specifiedBy.Arguments.ForName("url").Value.Raw); known {
			return schema
		}
	}
	schema := map[string]any{}
	setDescription(schema, definition.Description)
	return schema
}

// specifiedScalars maps the @specifiedBy URLs om knows to the schema of the scalar's JSON value. An entry is a
// scalar specification whose JSON form is a string and every one of whose values satisfies a JSON Schema format of
// the same meaning (https://json-schema.org/draft/2020-12/json-schema-validation#name-defined-formats). A scalar may
// be stricter than its format: andimarek/date-time fixes three fraction digits, for example. A scalar looser than
// every format is left out, as are those whose JSON form is a number: chillicream/duration allows a fraction and a
// sign that RFC 3339's duration does not, and the local times of chillicream and apollographql have no offset, which
// RFC 3339's time and date-time require.
//
// A URL is written without the ".html" that scalars.graphql.org's index links to; specifiedScalar reads either.
// https://scalars.graphql.org
var specifiedScalars = map[string]map[string]any{
	"https://scalars.graphql.org/andimarek/date-time":          {"type": "string", "format": "date-time"},
	"https://scalars.graphql.org/andimarek/local-date":         {"type": "string", "format": "date"},
	"https://scalars.graphql.org/apollographql/instant-v0.1":   {"type": "string", "format": "date-time"},
	"https://scalars.graphql.org/apollographql/localdate-v0.1": {"type": "string", "format": "date"},
	"https://scalars.graphql.org/chillicream/date":             {"type": "string", "format": "date"},
	"https://scalars.graphql.org/chillicream/date-time":        {"type": "string", "format": "date-time"},
	"https://scalars.graphql.org/chillicream/local-date":       {"type": "string", "format": "date"},
	"https://scalars.graphql.org/chillicream/uri":              {"type": "string", "format": "uri-reference"},
	"https://scalars.graphql.org/chillicream/url":              {"type": "string", "format": "uri"},
	"https://scalars.graphql.org/chillicream/uuid":             {"type": "string", "format": "uuid"},
}

// specifiedScalar is the schema specifiedScalars holds for url, with or without ".html".
func specifiedScalar(url string) (map[string]any, bool) {
	schema, known := specifiedScalars[strings.TrimSuffix(url, ".html")]
	return maps.Clone(schema), known
}

// builtinScalar is the schema of a value of a scalar the specification defines, or nil for a custom scalar. Int is
// 32-bit, Float a number, and ID a string or, as input coercion also accepts, an integer; result coercion serializes
// an ID as a string.
func builtinScalar(name string, input bool) map[string]any {
	switch name {
	case "Int":
		return map[string]any{"type": "integer", "minimum": -1 << 31, "maximum": 1<<31 - 1}
	case "Float":
		return map[string]any{"type": "number"}
	case "String":
		return map[string]any{"type": "string"}
	case "Boolean":
		return map[string]any{"type": "boolean"}
	case "ID":
		if input {
			return map[string]any{"type": []any{"string", "integer"}}
		}
		return map[string]any{"type": "string"}
	}
	return nil
}

func enumValues(definition *ast.Definition) []any {
	values := make([]any, len(definition.EnumValues))
	for i, value := range definition.EnumValues {
		values[i] = value.Name
	}
	return values
}

// typeSchema is the schema of a value of type t whose named type has the schema named gives: an array for a list,
// and null allowed unless t is non-null.
func typeSchema(api *ast.Schema, t *ast.Type, named func(*ast.Definition) map[string]any) map[string]any {
	var schema map[string]any
	if t.Elem != nil {
		schema = map[string]any{"type": "array", "items": typeSchema(api, t.Elem, named)}
	} else {
		schema = named(api.Types[t.NamedType])
	}
	if !t.NonNull {
		schema = nullable(schema)
	}
	return schema
}

// nullable is schema that also accepts null. It is {"anyOf": [schema, {"type": "null"}]}, written more compactly
// where that means the same: "null" added to a schema's type names, or one more branch of a lone anyOf. A schema that
// asserts nothing, as for a custom scalar om does not know, already accepts null.
func nullable(schema map[string]any) map[string]any {
	null := map[string]any{"type": "null"}
	widened := maps.Clone(schema)
	if kind, ok := schema["type"].(string); ok {
		widened["type"] = []any{kind, "null"}
		return widened
	}
	if kinds, ok := schema["type"].([]any); ok {
		widened["type"] = append(slices.Clone(kinds), "null")
		return widened
	}
	if branches, ok := schema["anyOf"].([]any); ok && len(schema) == 1 {
		widened["anyOf"] = append(slices.Clone(branches), null)
		return widened
	}
	if _, described := schema["description"]; len(schema) == 0 || len(schema) == 1 && described {
		return schema
	}
	return map[string]any{"anyOf": []any{schema, null}}
}

// closed is an object schema with exactly properties, and required when there are any.
func closed(properties map[string]any, required []any) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) != 0 {
		schema["required"] = required
	}
	return schema
}

// nonNull is t without its nullability, for a variable whose default stands in for null.
func nonNull(t *ast.Type) *ast.Type {
	return &ast.Type{NamedType: t.NamedType, Elem: t.Elem, NonNull: true}
}

// literal is the JSON value of a constant GraphQL value, such as a default. GraphQL's number grammars are JSON's, so
// numbers keep their text.
func literal(value *ast.Value) any {
	switch value.Kind {
	case ast.IntValue, ast.FloatValue:
		return json.Number(value.Raw)
	case ast.BooleanValue:
		return value.Raw == "true"
	case ast.NullValue:
		return nil
	case ast.ListValue:
		items := make([]any, len(value.Children))
		for i, child := range value.Children {
			items[i] = literal(child.Value)
		}
		return items
	case ast.ObjectValue:
		fields := make(map[string]any, len(value.Children))
		for _, child := range value.Children {
			fields[child.Name] = literal(child.Value)
		}
		return fields
	}
	return value.Raw
}

func setDescription(schema map[string]any, description string) {
	if description != "" {
		schema["description"] = description
	}
}

// resultSchema is a tool's output schema, from the selection set of operation: the envelope Operation.Result builds,
// whose data is exactly what the selection set resolves to. data is never null there: a response without data is an
// error result.
func resultSchema(api *ast.Schema, operation *ast.OperationDefinition) map[string]any {
	walk := selections{api: api, built: map[string]map[string]any{}}
	return envelopeSchema(walk.selection(rootType(api, operation), []occurrence{{set: operation.SelectionSet}}))
}

// selections builds the schemas of the values selection sets resolve to, following the specification's field
// collection (https://spec.graphql.org/September2025/#sec-Field-Collection), which gqlparser does not export:
//
//   - each response key, the alias or else the field's name, is a property whose schema is the field's type: a
//     scalar or enum by its type, a composite by its own selection set;
//   - a key is required unless @include or @skip with a variable may leave it out;
//   - __typename is {"const": "<Type>"}, recognised by name: gqlparser types it as a nullable String;
//   - every object is closed: the response has exactly the selected keys.
//
// Output object shapes depend on the selection, so they are inlined, never definitions. A selection set cannot
// recurse (fragment spreads must not form cycles), so inlining ends.
type selections struct {
	api *ast.Schema
	// built is the schema of each selection already built, by type and occurrences. Without it, a field under nested
	// interfaces is built once per possible type of each enclosing interface, which multiplies with depth. Schemas
	// share these subtrees, so nothing changes a schema once it is built.
	built map[string]map[string]any
}

// guard is the condition under which a selection is included: each variable a @skip or @include on the way to it
// names, with the value that includes it. The empty guard always holds.
type guard map[string]bool

// occurrence is a selection set reached for one value, with the guard that includes it.
type occurrence struct {
	set   ast.SelectionSet
	guard guard
}

// field is one response key that field collection gathers, with every occurrence of the field selected for it.
// Validation makes every field selected for one key the same field with the same arguments.
type field struct {
	key, name   string
	occurrences []occurrence
}

// selection is the schema of a value of composite type definition that the occurrences select on.
func (w selections) selection(definition *ast.Definition, occurrences []occurrence) map[string]any {
	key := definition.Name
	for _, o := range occurrences {
		key += fmt.Sprintf(" %p/%d/%s", o.set, len(o.set), o.guard)
	}
	if schema, built := w.built[key]; built {
		return schema
	}
	schema := w.composite(definition, occurrences)
	w.built[key] = schema
	return schema
}

// composite builds the schema of selection. On an object type it is one closed object.
//
// On an interface or union it is one closed branch per possible object type, collecting the fields that apply to
// that type, as "anyOf". Possible types that collect the same fields share a branch, whose __typename is an enum of
// their names. One more branch is for an object type the schema did not have when om compiled: it holds only the keys
// collected under type conditions every new possible type meets, which is exactly what field collection returns for
// such a type, and its __typename is none of the known names. So an API that adds a member to a union or an
// implementation of an interface does not break the tool.
func (w selections) composite(definition *ast.Definition, occurrences []occurrence) map[string]any {
	if definition.Kind == ast.Object {
		return w.object(definition, map[string]any{"const": definition.Name}, occurrences)
	}
	// GetPossibleTypes of an interface also holds the interfaces that implement it; only objects have values.
	objects := slices.DeleteFunc(slices.Clone(w.api.GetPossibleTypes(definition)), func(possible *ast.Definition) bool {
		return possible.Kind != ast.Object
	})
	slices.SortFunc(objects, func(a, b *ast.Definition) int { return strings.Compare(a.Name, b.Name) })
	// Group the possible types by the schema each collects, built with a placeholder __typename.
	var groups [][]*ast.Definition
	byShape := map[string]int{}
	known := make([]any, len(objects))
	for i, object := range objects {
		known[i] = object.Name
		shape := marshal(w.object(object, map[string]any{}, occurrences))
		if group, shared := byShape[shape]; shared {
			groups[group] = append(groups[group], object)
			continue
		}
		byShape[shape] = len(groups)
		groups = append(groups, []*ast.Definition{object})
	}
	schemas := []any{}
	shapes := map[string]bool{}
	for _, group := range groups {
		typename := map[string]any{"const": group[0].Name}
		if len(group) > 1 {
			names := make([]any, len(group))
			for i, object := range group {
				names[i] = object.Name
			}
			typename = map[string]any{"enum": names}
		}
		schema := w.object(group[0], typename, occurrences)
		schemas = append(schemas, schema)
		shapes[marshal(schema)] = true
	}
	unknown := map[string]any{"type": "string"}
	if len(known) != 0 {
		unknown["not"] = map[string]any{"enum": known}
	}
	if fallback := w.object(definition, unknown, occurrences); !shapes[marshal(fallback)] {
		schemas = append(schemas, fallback)
	}
	if len(schemas) == 1 {
		return schemas[0].(map[string]any)
	}
	return map[string]any{"anyOf": schemas}
}

// marshal is schema's JSON, deterministic because encoding/json sorts object keys. A schema om builds holds only
// JSON values, so it always marshals.
func marshal(schema map[string]any) string {
	data, _ := json.Marshal(schema)
	return string(data)
}

// object is the closed object a value of type definition is, its fields declared by definition and its __typename
// of schema typename. definition is an object type, or for the branch of a type added after compile, the interface or
// union.
func (w selections) object(definition *ast.Definition, typename map[string]any, parents []occurrence) map[string]any {
	// A type condition applies when it names the type, an interface it implements or a union it belongs to, as the
	// specification's DoesFragmentTypeApply says.
	applies := func(typeCondition string) bool {
		return typeCondition == definition.Name || slices.ContainsFunc(w.api.GetImplements(definition), func(implemented *ast.Definition) bool {
			return implemented.Name == typeCondition
		})
	}
	properties := map[string]any{}
	required := []any{}
	for _, f := range collect(applies, parents) {
		if f.name == "__typename" {
			properties[f.key] = typename
		} else {
			properties[f.key] = w.value(definition.Fields.ForName(f.name).Type, f.occurrences)
		}
		if f.always(parents) {
			required = append(required, f.key)
		}
	}
	return closed(properties, required)
}

// value is the schema of what a field of type t resolves to, the occurrences being the field's selections.
func (w selections) value(t *ast.Type, occurrences []occurrence) map[string]any {
	return typeSchema(w.api, t, func(definition *ast.Definition) map[string]any {
		switch definition.Kind {
		case ast.Scalar:
			return scalarSchema(definition, false)
		case ast.Enum:
			// Open, because APIs add enum values without a new version and a result must not fail the tool when one
			// does.
			return map[string]any{"type": "string", "examples": enumValues(definition)}
		}
		return w.selection(definition, occurrences)
	})
}

// collect is field collection over the selection sets of parents, keeping the fragments whose type conditions applies
// accepts. A fragment reached twice under one guard adds nothing the first time did not.
func collect(applies func(typeCondition string) bool, parents []occurrence) []*field {
	var fields []*field
	byKey := map[string]*field{}
	visited := map[string]bool{}
	var walk func(ast.SelectionSet, guard)
	walk = func(set ast.SelectionSet, outer guard) {
		for _, selection := range set {
			switch selection := selection.(type) {
			case *ast.Field:
				if inner, included := outer.with(selection.Directives); included {
					f := byKey[selection.Alias]
					if f == nil {
						f = &field{key: selection.Alias, name: selection.Name}
						byKey[f.key] = f
						fields = append(fields, f)
					}
					f.occurrences = append(f.occurrences, occurrence{selection.SelectionSet, inner})
				}
			case *ast.InlineFragment:
				if inner, included := outer.with(selection.Directives); included && (selection.TypeCondition == "" || applies(selection.TypeCondition)) {
					walk(selection.SelectionSet, inner)
				}
			case *ast.FragmentSpread:
				fragment := selection.Definition
				inner, included := outer.with(selection.Directives)
				if key := fragment.Name + " " + inner.String(); included && applies(fragment.TypeCondition) && !visited[key] {
					visited[key] = true
					walk(fragment.SelectionSet, inner)
				}
			}
		}
	}
	for _, parent := range parents {
		walk(parent.set, parent.guard)
	}
	return fields
}

// always reports whether the key is in every value that the parents select on: whether one of its occurrences is
// included under every parent's guard. When unsure it says no, so a key it calls optional may in fact be in every
// response, but a key it calls required always is.
func (f *field) always(parents []occurrence) bool {
	return slices.ContainsFunc(f.occurrences, func(o occurrence) bool {
		return !slices.ContainsFunc(parents, func(parent occurrence) bool { return !parent.guard.implies(o.guard) })
	})
}

// with is g and the conditions of the @skip and @include among directives, and whether a selection under them can be
// included at all: @skip(if: true), @include(if: false) or two opposite conditions on one variable never include it.
// https://spec.graphql.org/September2025/#sec--skip
func (g guard) with(directives ast.DirectiveList) (guard, bool) {
	inner := maps.Clone(g)
	for _, directive := range directives {
		if directive.Name != "skip" && directive.Name != "include" {
			continue
		}
		includes := directive.Name == "include"
		condition := directive.Arguments.ForName("if").Value
		if condition.Kind != ast.Variable {
			if (condition.Raw == "true") != includes {
				return nil, false
			}
			continue
		}
		if value, named := inner[condition.Raw]; named && value != includes {
			return nil, false
		}
		if inner == nil {
			inner = guard{}
		}
		inner[condition.Raw] = includes
	}
	return inner, true
}

// implies reports whether h holds whenever g does.
func (g guard) implies(h guard) bool {
	for variable, value := range h {
		if given, named := g[variable]; !named || given != value {
			return false
		}
	}
	return true
}

// String is g with its variables in order, to tell guards apart.
func (g guard) String() string {
	var text strings.Builder
	for _, variable := range slices.Sorted(maps.Keys(g)) {
		fmt.Fprintf(&text, "$%s=%v ", variable, g[variable])
	}
	return text.String()
}

// envelopeSchema is a tool's output schema: the structured result Operation.Result builds, whose data is the
// selection set's value and whose errors say which fields failed. Many hosts give the model the structured result
// alone, so the description of errors is one of the few places that says a result with errors is partial. Its items
// are the specification's error shape without locations, which point into a document the agent never wrote.
// https://spec.graphql.org/September2025/#sec-Errors
func envelopeSchema(data map[string]any) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"data": data,
			"errors": map[string]any{
				"description": "Present when the result is partial. Each error names the path of a field that failed: data is null there, or at the nearest nullable field above it.",
				"type":        "array",
				"minItems":    1,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"message":    map[string]any{"type": "string"},
						"path":       map[string]any{"type": "array", "items": map[string]any{"type": []any{"string", "integer"}}},
						"extensions": map[string]any{"type": "object"},
					},
					"required":             []any{"message"},
					"additionalProperties": false,
				},
			},
			"extensions": map[string]any{
				"description": "What the API reports beside the data, such as query cost or rate-limit state.",
				"type":        "object",
			},
		},
		"required":             []any{"data"},
		"additionalProperties": false,
	}
}
