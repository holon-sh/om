package graphql

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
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
// verbatim. A variable is required when it is non-null and has no default. A variable with a default is optional and,
// unless the default is null, not nullable: omitting it gives the default, and an explicit null would bypass it, which
// an agent rarely means (https://spec.graphql.org/September2025/#sec-Coercing-Variable-Values). A variable's
// description is its own (September 2025 allows one on a variable definition); without one, when every use passes it
// to an argument of one description, it is that description, so the agent reads what the schema says the value means.
func variablesSchema(api *ast.Schema, operation *ast.OperationDefinition) (schema map[string]any, definitions map[string]map[string]any) {
	inputs := inputSchemas{api: api, definitions: map[string]map[string]any{}}
	arguments := passedTo(operation)
	properties := map[string]any{}
	required := []any{}
	for _, variable := range operation.VariableDefinitions {
		var property map[string]any
		if variable.DefaultValue != nil {
			t := variable.Type
			if variable.DefaultValue.Kind != ast.NullValue {
				t = nonNull(t)
			}
			property = inputs.schema(t)
			property["default"] = inputs.literal(variable.DefaultValue, variable.Type)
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
	definitions map[string]map[string]any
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
	if definition.Kind == ast.Scalar {
		if definition.Name == "ID" {
			// Input coercion accepts an integer for an ID as well as a string.
			return map[string]any{"type": []any{"string", "integer"}}
		}
		return scalarSchema(definition)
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
				property["default"] = b.literal(field.DefaultValue, field.Type)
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

// passedTo is, for each variable that every use in operation passes to an argument of one description, that
// description. A use inside a list or an input object passes the variable to no argument, so to no description.
func passedTo(operation *ast.OperationDefinition) map[string]string {
	described := map[string]string{}
	// A fragment passes the same variables to the same arguments wherever it is spread, so one walk of it is enough.
	walked := map[string]bool{}
	var value func(*ast.Value, string)
	value = func(v *ast.Value, description string) {
		if v.Kind == ast.Variable {
			if previous, seen := described[v.Raw]; seen && previous != description {
				description = ""
			}
			described[v.Raw] = description
		}
		for _, child := range v.Children {
			value(child.Value, "")
		}
	}
	arguments := func(given ast.ArgumentList, declared ast.ArgumentDefinitionList) {
		for _, argument := range given {
			value(argument.Value, declared.ForName(argument.Name).Description)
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
				if fragment := selection.Definition; !walked[fragment.Name] {
					walked[fragment.Name] = true
					directives(fragment.Directives)
					selections(fragment.SelectionSet)
				}
			}
		}
	}
	directives(operation.Directives)
	selections(operation.SelectionSet)
	return described
}

// scalarSchema is the schema of a scalar value. Int is 32-bit, Float a number, and ID a string, as result coercion
// serializes it. A custom scalar is what its @specifiedBy URL says when om knows the URL (specifiedScalars), otherwise
// {} with the scalar's description, since a custom scalar's coercion is the API's own
// (https://spec.graphql.org/September2025/#sec-Scalars.Custom-Scalars).
func scalarSchema(definition *ast.Definition) map[string]any {
	switch definition.Name {
	case "Int":
		return map[string]any{"type": "integer", "minimum": math.MinInt32, "maximum": math.MaxInt32}
	case "Float":
		return map[string]any{"type": "number"}
	case "String":
		return map[string]any{"type": "string"}
	case "Boolean":
		return map[string]any{"type": "boolean"}
	case "ID":
		return map[string]any{"type": "string"}
	}
	if specifiedBy := definition.Directives.ForName("specifiedBy"); specifiedBy != nil {
		if format, known := specifiedScalars[strings.TrimSuffix(specifiedBy.Arguments.ForName("url").Value.Raw, ".html")]; known {
			return map[string]any{"type": "string", "format": format}
		}
	}
	schema := map[string]any{}
	setDescription(schema, definition.Description)
	return schema
}

// specifiedScalars maps the @specifiedBy URLs om knows to the format of the scalar's JSON value. An entry is a
// scalar specification whose JSON form is a string and every one of whose values satisfies a JSON Schema format of
// the same meaning (https://json-schema.org/draft/2020-12/json-schema-validation#name-defined-formats). A scalar may
// be stricter than its format: andimarek/date-time fixes three fraction digits, for example. A scalar looser than
// every format is left out, as are those whose JSON form is a number: chillicream/duration allows a fraction and a
// sign that RFC 3339's duration does not, and the local times of chillicream and apollographql have no offset, which
// RFC 3339's time and date-time require.
//
// A URL is written without the ".html" that scalars.graphql.org's index links to; scalarSchema reads either.
// https://scalars.graphql.org
var specifiedScalars = map[string]string{
	"https://scalars.graphql.org/andimarek/date-time":          "date-time",
	"https://scalars.graphql.org/andimarek/local-date":         "date",
	"https://scalars.graphql.org/apollographql/instant-v0.1":   "date-time",
	"https://scalars.graphql.org/apollographql/localdate-v0.1": "date",
	"https://scalars.graphql.org/chillicream/date":             "date",
	"https://scalars.graphql.org/chillicream/date-time":        "date-time",
	"https://scalars.graphql.org/chillicream/local-date":       "date",
	"https://scalars.graphql.org/chillicream/uri":              "uri-reference",
	"https://scalars.graphql.org/chillicream/url":              "uri",
	"https://scalars.graphql.org/chillicream/uuid":             "uuid",
}

func enumValues(definition *ast.Definition) []any {
	values := make([]any, len(definition.EnumValues))
	for i, value := range definition.EnumValues {
		values[i] = value.Name
	}
	return values
}

// typeSchema is the schema of a value of type t whose named type has the schema named gives: an array for a list,
// and null allowed exactly when t is nullable.
func typeSchema(api *ast.Schema, t *ast.Type, named func(*ast.Definition) map[string]any) map[string]any {
	var schema map[string]any
	if t.Elem != nil {
		schema = map[string]any{"type": "array", "items": typeSchema(api, t.Elem, named)}
	} else {
		schema = named(api.Types[t.NamedType])
	}
	if _, described := schema["description"]; len(schema) == 0 || len(schema) == 1 && described {
		if t.NonNull {
			schema["not"] = map[string]any{"type": "null"}
		}
		return schema
	}
	if !t.NonNull {
		return nullable(schema)
	}
	return schema
}

// nullable is schema that also accepts null. It is {"anyOf": [schema, {"type": "null"}]}, written more compactly
// where that means the same: "null" added to a schema's type names, or one more branch of a lone anyOf. Adding "null"
// to the type names means the same only because om puts no keyword that rejects null, such as enum or const, beside a
// type.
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

// nonNull is t without its nullability, for a variable whose default stands in for null and a OneOf input field.
func nonNull(t *ast.Type) *ast.Type {
	return &ast.Type{NamedType: t.NamedType, Elem: t.Elem, NonNull: true}
}

// literal is the JSON value of a constant GraphQL value of type t, such as a default. GraphQL's number grammars are
// JSON's, so numbers keep their text. A lone value for a list is the list of it, as input coercion makes it
// (https://spec.graphql.org/September2025/#sec-List.Input-Coercion), at any depth: the type of an input object's
// field is the one the schema declares. t is nil within a custom scalar's value, whose coercion is the API's own.
func (b inputSchemas) literal(value *ast.Value, t *ast.Type) any {
	var item *ast.Type
	if t != nil {
		item = t.Elem
	}
	switch {
	case value.Kind == ast.NullValue:
		return nil
	case value.Kind == ast.ListValue:
		items := make([]any, len(value.Children))
		for i, child := range value.Children {
			items[i] = b.literal(child.Value, item)
		}
		return items
	case item != nil:
		return []any{b.literal(value, item)}
	case value.Kind == ast.IntValue, value.Kind == ast.FloatValue:
		return json.Number(value.Raw)
	case value.Kind == ast.BooleanValue:
		return value.Raw == "true"
	case value.Kind == ast.ObjectValue:
		var declared ast.FieldList
		if t != nil {
			declared = b.api.Types[t.NamedType].Fields
		}
		fields := make(map[string]any, len(value.Children))
		for _, child := range value.Children {
			var field *ast.Type
			if definition := declared.ForName(child.Name); definition != nil {
				field = definition.Type
			}
			fields[child.Name] = b.literal(child.Value, field)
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

// resultSchema is a tool's output schema, from the selection set of operation: the structured result Operation.Result
// builds, and the payload of each event Subscription.Occurrence delivers. Its data is exactly what the selection set
// resolves to, and never null: a response without data is an error result. Its errors say which fields failed; many
// hosts give the model the structured result alone, so the description of errors is one of the few places that says a
// result with errors is partial. Each error is the specification's error shape without locations, which point into a
// document the agent never wrote.
// https://spec.graphql.org/September2025/#sec-Errors
func resultSchema(api *ast.Schema, operation *ast.OperationDefinition) map[string]any {
	root := api.Query
	switch operation.Operation {
	case ast.Mutation:
		root = api.Mutation
	case ast.Subscription:
		root = api.Subscription
	}
	walk := selections{api: api, built: map[string]map[string]any{}}
	return closed(map[string]any{
		// The operation's selection set is that of a field the root type resolves to.
		"data": walk.selection(root, []occurrence{{field: &ast.Field{SelectionSet: operation.SelectionSet}}}),
		"errors": map[string]any{
			"description": "Present when the result is partial. Each error names the path of a field that failed: data is null there, or at the nearest nullable field above it.",
			"type":        "array",
			"minItems":    1,
			"items": closed(map[string]any{
				"message":    map[string]any{"type": "string"},
				"path":       map[string]any{"type": "array", "items": map[string]any{"type": []any{"string", "integer"}}},
				"extensions": map[string]any{"type": "object"},
			}, []any{"message"}),
		},
		"extensions": map[string]any{
			"description": "What the API reports beside the data, such as query cost or rate-limit state.",
			"type":        "object",
		},
	}, []any{"data"})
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

// guard is what must hold for a selection to be included: each condition on the way to it, with the value that
// includes it. The empty guard always holds. fmt prints a map with its keys sorted, so a guard's printed text tells
// guards apart.
type guard map[condition]bool

// condition is one thing a selection's inclusion depends on: the variable a @skip or @include names, or, in the branch
// of a type added after compile, whether the value the occurrences select on meets a type condition on another
// interface or union.
type condition struct {
	variable string
	on       string
	value    *occurrence
}

// occurrence is one selection of a field, reached for one value, with the guard that includes it.
type occurrence struct {
	field *ast.Field
	guard guard
}

// field is every occurrence of one response key that field collection gathers; the first names the key and the
// field. Validation makes every field selected for one key the same field with the same arguments, though fragments on
// different interfaces may declare it with different types.
type field []occurrence

// selection is the schema of a value of composite type definition that the occurrences select on.
func (w selections) selection(definition *ast.Definition, occurrences []occurrence) map[string]any {
	key := definition.Name
	for _, o := range occurrences {
		key += fmt.Sprintf(" %p/%v", o.field.SelectionSet, o.guard)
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
// their names. One more branch is for an object type the schema did not have when om compiled, which is none of its
// object types but may implement any interface or join any union: the keys collected outside type conditions it is
// sure to meet are required, those under a condition on another interface or union optional, those under a condition
// on an object type absent, and its __typename is none of the known names. That is what field collection can return
// for such a type, so an API that adds a member to a union or an implementation of an interface does not break the
// tool.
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
	byShape := map[string][]*ast.Definition{}
	for _, object := range objects {
		shape := marshal(w.object(object, map[string]any{}, occurrences))
		byShape[shape] = append(byShape[shape], object)
	}
	schemas := []any{}
	for _, group := range slices.SortedFunc(maps.Values(byShape), func(a, b []*ast.Definition) int {
		return strings.Compare(a[0].Name, b[0].Name)
	}) {
		typename := map[string]any{"const": group[0].Name}
		if len(group) > 1 {
			typename = map[string]any{"enum": names(group)}
		}
		schemas = append(schemas, w.object(group[0], typename, occurrences))
	}
	unknown := map[string]any{"type": "string"}
	if len(objects) != 0 {
		unknown["not"] = map[string]any{"enum": names(objects)}
	}
	// The fallback is its own branch unless it is a group's schema. With __typename it never is: its __typename differs
	// from every group's. Without it, a group's schema is the shape it was grouped by.
	fallback := w.object(definition, unknown, occurrences)
	if _, shared := byShape[marshal(fallback)]; !shared {
		schemas = append(schemas, fallback)
	}
	if len(schemas) == 1 {
		return schemas[0].(map[string]any)
	}
	return map[string]any{"anyOf": schemas}
}

func names(definitions []*ast.Definition) []any {
	names := make([]any, len(definitions))
	for i, definition := range definitions {
		names[i] = definition.Name
	}
	return names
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
	// A type condition applies when there is none, or when it names the type, an interface it implements or a union it
	// belongs to, as the specification's DoesFragmentTypeApply says. A type added after compile is no object type the
	// schema has, but may implement another interface or join another union: a condition on one is an unknown, as a
	// variable of @include is, so the keys under it are optional. The unknown is this value's own.
	applies := func(typeCondition string) (guard, bool) {
		if typeCondition == "" || typeCondition == definition.Name || slices.ContainsFunc(w.api.GetImplements(definition), func(implemented *ast.Definition) bool {
			return implemented.Name == typeCondition
		}) {
			return nil, true
		}
		if definition.Kind != ast.Object && w.api.Types[typeCondition].IsAbstractType() {
			return guard{{on: typeCondition, value: &parents[0]}: true}, true
		}
		return nil, false
	}
	properties := map[string]any{}
	required := []any{}
	for _, f := range collect(applies, parents) {
		selected := f[0].field
		if selected.Name == "__typename" {
			properties[selected.Alias] = typename
		} else {
			properties[selected.Alias] = w.value(definition.Fields.ForName(selected.Name), f)
		}
		if f.always(parents) {
			required = append(required, selected.Alias)
		}
	}
	return closed(properties, required)
}

// value is the schema of what the key f resolves to, declared being its field on the type collected for. Without one,
// the key is selected only under other interfaces or unions, which may declare the field with different types: a type
// added after compile resolves it with one of them, so the value is any of their whole schemas, never a list mixing
// their items.
func (w selections) value(declared *ast.FieldDefinition, f field) map[string]any {
	if declared != nil {
		return w.typed(declared.Type, f)
	}
	// Declarations whose values select the same shape are one alternative.
	var schemas []any
	seenType, seenShape := map[string]bool{}, map[string]bool{}
	for _, o := range f {
		t := o.field.Definition.Type
		if key := t.String(); !seenType[key] {
			seenType[key] = true
			schema := w.typed(t, f)
			if shape := marshal(schema); !seenShape[shape] {
				seenShape[shape] = true
				schemas = append(schemas, schema)
			}
		}
	}
	if len(schemas) == 1 {
		return schemas[0].(map[string]any)
	}
	return map[string]any{"anyOf": schemas}
}

// typed is the schema of a value of type t that the occurrences f select on.
func (w selections) typed(t *ast.Type, f field) map[string]any {
	return typeSchema(w.api, t, func(definition *ast.Definition) map[string]any {
		switch definition.Kind {
		case ast.Scalar:
			return scalarSchema(definition)
		case ast.Enum:
			// Open, because APIs add enum values without a new version and a result must not fail the tool when one
			// does.
			return map[string]any{"type": "string", "examples": enumValues(definition)}
		}
		return w.selection(definition, f)
	})
}

// collect is field collection over the selection sets of parents, keeping the fragments whose type conditions applies
// accepts, under the guard it gives. A fragment reached twice under one guard adds nothing the first time did not.
func collect(applies func(typeCondition string) (guard, bool), parents []occurrence) []field {
	var fields []field
	byKey := map[string]int{}
	visited := map[string]bool{}
	var walk func(ast.SelectionSet, guard)
	walk = func(set ast.SelectionSet, outer guard) {
		for _, selection := range set {
			switch selection := selection.(type) {
			case *ast.Field:
				if inner, included := outer.with(selection.Directives); included {
					i, seen := byKey[selection.Alias]
					if !seen {
						i = len(fields)
						byKey[selection.Alias] = i
						fields = append(fields, nil)
					}
					fields[i] = append(fields[i], occurrence{selection, inner})
				}
			case *ast.InlineFragment:
				condition, applied := applies(selection.TypeCondition)
				if inner, included := outer.with(selection.Directives); included && applied {
					walk(selection.SelectionSet, inner.and(condition))
				}
			case *ast.FragmentSpread:
				fragment := selection.Definition
				condition, applied := applies(fragment.TypeCondition)
				inner, included := outer.with(selection.Directives)
				inner = inner.and(condition)
				if key := fmt.Sprint(fragment.Name, " ", inner); included && applied && !visited[key] {
					visited[key] = true
					walk(fragment.SelectionSet, inner)
				}
			}
		}
	}
	for _, parent := range parents {
		walk(parent.field.SelectionSet, parent.guard)
	}
	return fields
}

// always reports whether the key is in every value that the parents select on: whether, under each parent's guard,
// one of its occurrences is included. When unsure it says no, so a key it calls optional may in fact be in every
// response, but a key it calls required always is.
func (f field) always(parents []occurrence) bool {
	return !slices.ContainsFunc(parents, func(parent occurrence) bool {
		return !slices.ContainsFunc(f, func(o occurrence) bool { return parent.guard.implies(o.guard) })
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
		test := directive.Arguments.ForName("if").Value
		if test.Kind != ast.Variable {
			if (test.Raw == "true") != includes {
				return nil, false
			}
			continue
		}
		variable := condition{variable: test.Raw}
		if value, named := inner[variable]; named && value != includes {
			return nil, false
		}
		if inner == nil {
			inner = guard{}
		}
		inner[variable] = includes
	}
	return inner, true
}

// and is the guard that holds when both g and h do.
func (g guard) and(h guard) guard {
	if len(h) == 0 {
		return g
	}
	both := maps.Clone(h)
	maps.Copy(both, g)
	return both
}

// implies reports whether h holds whenever g does.
func (g guard) implies(h guard) bool {
	for condition, value := range h {
		if given, named := g[condition]; !named || given != value {
			return false
		}
	}
	return true
}
