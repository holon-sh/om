package graphql

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
)

// This file is om's mapping from GraphQL types to JSON Schema 2020-12. No specification defines one, so om owns it,
// and every rule below is one place to change. It follows the specification's input coercion and result coercion:
// https://spec.graphql.org/September2025/#sec-Scalars
//
// Each function takes an operation that passed validation against api, and reaches the fragments it spreads through
// FragmentSpread.Definition, which validation sets. Field definitions it reads from the schema, by the type each
// selection is on.

// variablesSchema is a tool's input schema, from the variables of operation, and the definitions it references as
// "#/$defs/<Name>": the input objects and enums its variables reach, by type name.
//
// The schema is an object with one property per variable, closed, so the validated arguments are the variables
// verbatim. A variable is required when it is non-null and has no default. A variable with a default is optional and
// not nullable: omitting it gives the default, and an explicit null would bypass it, which an agent rarely means
// (https://spec.graphql.org/September2025/#sec-Coercing-Variable-Values). A variable's description is its own
// (September 2025 allows one on a variable definition); without one, when every use passes it to one argument, it is
// that argument's description, so the agent reads what the schema says the value means.
func variablesSchema(api *ast.Schema, operation *ast.OperationDefinition) (map[string]any, map[string]any) {
	inputs := inputSchemas{api: api, definitions: map[string]any{}}
	arguments := passedTo(api, operation)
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
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) != 0 {
		schema["required"] = required
	}
	return schema, inputs.definitions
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
	var schema map[string]any
	if t.Elem != nil {
		schema = map[string]any{"type": "array", "items": b.schema(t.Elem)}
	} else {
		schema = b.named(b.api.Types[t.NamedType])
	}
	if !t.NonNull {
		schema = nullable(schema)
	}
	return schema
}

func (b inputSchemas) named(definition *ast.Definition) map[string]any {
	switch definition.Kind {
	case ast.Enum:
		b.define(definition, func() map[string]any {
			return map[string]any{"type": "string", "enum": enumValues(definition)}
		})
	case ast.InputObject:
		b.define(definition, func() map[string]any { return b.object(definition) })
	default:
		return scalarSchema(definition, true)
	}
	return map[string]any{"$ref": "#/$defs/" + definition.Name}
}

// define adds the definition of a named type once. It claims the name before building, so an input object that
// reaches itself refers to the definition being built.
func (b inputSchemas) define(definition *ast.Definition, build func() map[string]any) {
	if _, defined := b.definitions[definition.Name]; defined {
		return
	}
	b.definitions[definition.Name] = nil
	schema := build()
	setDescription(schema, definition.Description)
	b.definitions[definition.Name] = schema
}

func (b inputSchemas) object(definition *ast.Definition) map[string]any {
	oneOf := definition.Directives.ForName("oneOf") != nil
	properties := map[string]any{}
	required := []any{}
	for _, field := range definition.Fields {
		var property map[string]any
		switch {
		case oneOf:
			property = b.schema(nonNull(field.Type))
		default:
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
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if oneOf {
		schema["minProperties"], schema["maxProperties"] = 1, 1
	} else if len(required) != 0 {
		schema["required"] = required
	}
	return schema
}

// passedTo is, for each variable that every use in operation passes to one argument, that argument's description.
// A use inside a list or an input object passes the variable to no argument.
func passedTo(api *ast.Schema, operation *ast.OperationDefinition) map[string]string {
	uses := map[string]map[*ast.ArgumentDefinition]bool{}
	var value func(*ast.Value, *ast.ArgumentDefinition)
	value = func(v *ast.Value, argument *ast.ArgumentDefinition) {
		if v.Kind == ast.Variable {
			if uses[v.Raw] == nil {
				uses[v.Raw] = map[*ast.ArgumentDefinition]bool{}
			}
			uses[v.Raw][argument] = true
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
			if definition := api.Directives[directive.Name]; definition != nil {
				arguments(directive.Arguments, definition.Arguments)
			}
		}
	}
	var selections func(*ast.Definition, ast.SelectionSet)
	selections = func(parent *ast.Definition, set ast.SelectionSet) {
		for _, selection := range set {
			switch selection := selection.(type) {
			case *ast.Field:
				directives(selection.Directives)
				if field := parent.Fields.ForName(selection.Name); field != nil {
					arguments(selection.Arguments, field.Arguments)
					selections(api.Types[field.Type.Name()], selection.SelectionSet)
				}
			case *ast.InlineFragment:
				directives(selection.Directives)
				selections(cmp.Or(api.Types[selection.TypeCondition], parent), selection.SelectionSet)
			case *ast.FragmentSpread:
				directives(selection.Directives)
				// Validation forbids fragment cycles, so the walk ends.
				selections(api.Types[selection.Definition.TypeCondition], selection.Definition.SelectionSet)
			}
		}
	}
	directives(operation.Directives)
	selections(rootType(api, operation), operation.SelectionSet)
	descriptions := map[string]string{}
	for variable, arguments := range uses {
		if len(arguments) == 1 {
			for argument := range arguments {
				if argument != nil {
					descriptions[variable] = argument.Description
				}
			}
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
		if url := specifiedBy.Arguments.ForName("url"); url != nil {
			if schema, known := specifiedScalars[strings.TrimSuffix(url.Value.Raw, ".html")]; known {
				return maps.Clone(schema)
			}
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
// A URL is written without the ".html" that scalars.graphql.org's index links to; scalarSchema reads either.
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

// nullable is schema that also accepts null: by adding "null" to its type names, as one more branch of an anyOf, or
// as an alternative to a reference. A custom scalar om does not know asserts nothing, so it already accepts null.
func nullable(schema map[string]any) map[string]any {
	null := map[string]any{"type": "null"}
	widened := maps.Clone(schema)
	switch kind := schema["type"].(type) {
	case string:
		widened["type"] = []any{kind, "null"}
	case []any:
		widened["type"] = append(slices.Clone(kind), "null")
	default:
		if branches, ok := schema["anyOf"].([]any); ok {
			widened["anyOf"] = append(slices.Clone(branches), null)
		} else if _, ok := schema["$ref"]; ok {
			return map[string]any{"anyOf": []any{schema, null}}
		}
	}
	return widened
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

// selectionSchema is the exact schema of the value a selection set on type parent resolves to, following the
// specification's field collection (https://spec.graphql.org/September2025/#sec-Field-Collection):
//
//   - each response key (the alias, or the field name) is a property whose schema is the field's type: a leaf by
//     outputSchema, a composite by its own selection set;
//   - a key is required unless every selection of it is under @include or @skip, which may leave it out;
//   - __typename is {"const": "<Type>"};
//   - on an interface or union, one object schema per possible type, collecting the fields that apply to that type;
//     possible types that collect the same fields share one branch, whose __typename is an enum of their names;
//     plus one branch for a possible type the schema did not have when om compiled, holding only the keys collected
//     outside every type condition, which is exactly what field collection returns for such a type; the branches are
//     "anyOf". So an API that adds a member to a union or an implementation of an interface does not break the tool;
//   - every object is closed: the response has exactly the selected keys.
//
// Output object shapes depend on the selection, so they are inlined, never definitions. A selection set cannot
// recurse (fragment spreads must not form cycles), so inlining ends.
//
// TODO over gqlparser's ast.SelectionSet, collecting per possible type with validator-resolved definitions; gqlparser
// exports no field collection. Three things it does differently from what this walk needs: Schema.GetPossibleTypes
// of an interface also returns the interfaces that implement it, so keep the objects; __typename is typed as a
// nullable String, so recognise it by name; and a response key is Field.Alias, which is the field's name when the
// document gives no alias.
func selectionSchema() map[string]any {
	panic("not implemented")
}

// envelopeSchema is a tool's output schema: the structured result Operation.Result builds, whose data is the
// selection set's value and whose errors say which fields failed.
func envelopeSchema(data map[string]any) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"data": data,
			"errors": map[string]any{
				"description": "Errors raised while resolving fields. data is null at each path, or at its nearest nullable parent.",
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
