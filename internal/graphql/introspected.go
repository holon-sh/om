package graphql

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
)

// buildSchema reads the JSON of an introspection result, {"data": {"__schema": ...}} or {"__schema": ...}, as the
// schema it describes. gqlparser reads only SDL and has no counterpart of graphql-js's buildClientSchema
// (vektah/gqlparser#125), so om turns each __Type into the definition it describes, in the result's order, and lets
// validSchema drop the built-in ones, validate the rest and resolve possible types and implementations, as it does for
// SDL. An introspection result reports no applied directive except those the specification gives fields of
// their own, so it keeps descriptions, default values, specifiedByURL as @specifiedBy, isOneOf as @oneOf, and
// deprecation as @deprecated on fields, arguments, input fields and enum values.
// https://spec.graphql.org/September2025/#sec-Schema-Introspection
//
// Input that is not an introspection result, or describes no valid schema, is an error.
func buildSchema(data []byte) (*ast.Schema, error) {
	schema, err := readIntrospection(data)
	if err != nil {
		var invalid *gqlerror.Error
		if errors.As(err, &invalid) {
			// A built definition has no line or column to point at.
			err = errors.New(invalid.Message)
		}
		return nil, fmt.Errorf("introspection result: %w", err)
	}
	return schema, nil
}

func readIntrospection(data []byte) (*ast.Schema, error) {
	var result struct {
		Data struct {
			Schema *introspectionSchema `json:"__schema"`
		} `json:"data"`
		Schema *introspectionSchema `json:"__schema"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	schema := result.Schema
	if result.Data.Schema != nil {
		schema = result.Data.Schema
	}
	if schema == nil {
		return nil, errors.New("no __schema")
	}
	document, err := schema.document()
	if err != nil {
		return nil, err
	}
	return validSchema(document)
}

// The introspection result as the September 2025 edition shapes it. A field an older server does not report decodes
// as its zero value, which says the same thing: no description, not deprecated, not OneOf.
type (
	introspectionSchema struct {
		Description      string
		QueryType        *introspectionTypeRef
		MutationType     *introspectionTypeRef
		SubscriptionType *introspectionTypeRef
		Types            []introspectionType
		Directives       []introspectionDirective
	}
	introspectionType struct {
		Kind           ast.DefinitionKind
		Name           string
		Description    string
		SpecifiedByURL *string
		IsOneOf        bool
		Fields         []introspectionField
		InputFields    []introspectionInputValue
		Interfaces     []introspectionTypeRef
		EnumValues     []introspectionEnumValue
		PossibleTypes  []introspectionTypeRef
	}
	introspectionField struct {
		Name        string
		Description string
		Args        []introspectionInputValue
		Type        *introspectionTypeRef
		introspectionDeprecation
	}
	introspectionInputValue struct {
		Name         string
		Description  string
		Type         *introspectionTypeRef
		DefaultValue *string
		introspectionDeprecation
	}
	introspectionEnumValue struct {
		Name        string
		Description string
		introspectionDeprecation
	}
	introspectionDirective struct {
		Name         string
		Description  string
		IsRepeatable bool
		Locations    []ast.DirectiveLocation
		Args         []introspectionInputValue
	}
	// introspectionTypeRef is a named type, or a list or non-null wrapper of the type in OfType.
	introspectionTypeRef struct {
		Kind   string
		Name   string
		OfType *introspectionTypeRef
	}
	introspectionDeprecation struct {
		IsDeprecated      bool
		DeprecationReason *string
	}
)

// document is the type system s describes, built-in types and directives included: validSchema drops those.
func (s *introspectionSchema) document() (*ast.SchemaDocument, error) {
	if s.QueryType == nil {
		return nil, errors.New("no query type")
	}

	root := &ast.SchemaDefinition{Description: s.Description}
	for _, r := range []struct {
		operation ast.Operation
		typ       *introspectionTypeRef
	}{{ast.Query, s.QueryType}, {ast.Mutation, s.MutationType}, {ast.Subscription, s.SubscriptionType}} {
		if r.typ != nil {
			root.OperationTypes = append(root.OperationTypes, &ast.OperationTypeDefinition{
				Operation: r.operation, Type: r.typ.Name,
			})
		}
	}
	document := &ast.SchemaDocument{Schema: ast.SchemaDefinitionList{root}}
	for _, t := range s.Types {
		definition, err := t.definition()
		if err != nil {
			return nil, err
		}
		document.Definitions = append(document.Definitions, definition)
	}
	for _, d := range s.Directives {
		arguments, err := introspectedArguments("@"+d.Name, d.Args)
		if err != nil {
			return nil, err
		}
		document.Directives = append(document.Directives, &ast.DirectiveDefinition{
			Name: d.Name, Description: d.Description, Arguments: arguments, Locations: d.Locations,
			IsRepeatable: d.IsRepeatable,
		})
	}
	return document, nil
}

func (t introspectionType) definition() (*ast.Definition, error) {
	definition := &ast.Definition{Kind: t.Kind, Name: t.Name, Description: t.Description}
	switch t.Kind {
	case ast.Scalar:
		if t.SpecifiedByURL != nil {
			definition.Directives = ast.DirectiveList{appliedDirective("specifiedBy", "url", t.SpecifiedByURL)}
		}
	case ast.Object, ast.Interface:
		for _, i := range t.Interfaces {
			name, err := i.named(t.Name)
			if err != nil {
				return nil, err
			}
			definition.Interfaces = append(definition.Interfaces, name)
		}
		for _, f := range t.Fields {
			coordinate := t.Name + "." + f.Name
			typ, err := f.Type.build(coordinate)
			if err != nil {
				return nil, err
			}
			arguments, err := introspectedArguments(coordinate, f.Args)
			if err != nil {
				return nil, err
			}
			definition.Fields = append(definition.Fields, &ast.FieldDefinition{
				Name: f.Name, Description: f.Description, Arguments: arguments, Type: typ,
				Directives: f.directives(),
			})
		}
	case ast.Union:
		for _, p := range t.PossibleTypes {
			name, err := p.named(t.Name)
			if err != nil {
				return nil, err
			}
			definition.Types = append(definition.Types, name)
		}
	case ast.Enum:
		for _, v := range t.EnumValues {
			definition.EnumValues = append(definition.EnumValues, &ast.EnumValueDefinition{
				Name: v.Name, Description: v.Description, Directives: v.directives(),
			})
		}
	case ast.InputObject:
		if t.IsOneOf {
			definition.Directives = ast.DirectiveList{appliedDirective("oneOf", "", nil)}
		}
		for _, f := range t.InputFields {
			coordinate := t.Name + "." + f.Name
			typ, value, err := f.build(coordinate)
			if err != nil {
				return nil, err
			}
			definition.Fields = append(definition.Fields, &ast.FieldDefinition{
				Name: f.Name, Description: f.Description, Type: typ, DefaultValue: value,
				Directives: f.directives(),
			})
		}
	default:
		return nil, fmt.Errorf("type %q has the unknown kind %q", t.Name, t.Kind)
	}
	return definition, nil
}

func introspectedArguments(coordinate string, arguments []introspectionInputValue) (ast.ArgumentDefinitionList, error) {
	var definitions ast.ArgumentDefinitionList
	for _, a := range arguments {
		typ, value, err := a.build(coordinate + "(" + a.Name + ":)")
		if err != nil {
			return nil, err
		}
		definitions = append(definitions, &ast.ArgumentDefinition{
			Name: a.Name, Description: a.Description, Type: typ, DefaultValue: value,
			Directives: a.directives(),
		})
	}
	return definitions, nil
}

// build is the input value's type and default value. Introspection reports a default as the GraphQL literal that
// would declare it, so it is parsed as one: as the default of an argument in a one-field schema, where the parser
// accepts only a constant value.
func (v introspectionInputValue) build(coordinate string) (*ast.Type, *ast.Value, error) {
	typ, err := v.Type.build(coordinate)
	if err != nil || v.DefaultValue == nil {
		return typ, nil, err
	}
	// The newline ends a comment the literal might open, so it cannot swallow the rest of the declaration.
	parsed, err := parser.ParseSchema(&ast.Source{Input: "type T { f(a: Int = " + *v.DefaultValue + "\n): Int }"})
	if err != nil || len(parsed.Definitions) != 1 || len(parsed.Definitions[0].Fields) != 1 ||
		len(parsed.Definitions[0].Fields[0].Arguments) != 1 || len(parsed.Definitions[0].Fields[0].Arguments[0].Directives) != 0 {
		return nil, nil, fmt.Errorf("%s: the default value %q is not a GraphQL constant", coordinate, *v.DefaultValue)
	}
	return typ, parsed.Definitions[0].Fields[0].Arguments[0].DefaultValue, nil
}

// build is the type r refers to. A wrapper with no type inside was cut off by a query that asked for too few levels
// of ofType.
func (r *introspectionTypeRef) build(coordinate string) (*ast.Type, error) {
	switch {
	case r == nil:
		return nil, fmt.Errorf("%s: the type reference is cut off", coordinate)
	case r.Kind == "NON_NULL":
		typ, err := r.OfType.build(coordinate)
		if err != nil {
			return nil, err
		}
		typ.NonNull = true
		return typ, nil
	case r.Kind == "LIST":
		typ, err := r.OfType.build(coordinate)
		if err != nil {
			return nil, err
		}
		return ast.ListType(typ, nil), nil
	}
	name, err := r.named(coordinate)
	if err != nil {
		return nil, err
	}
	return ast.NamedType(name, nil), nil
}

// named is the name of the type r refers to. An empty name is no name: gqlparser reads a type with an empty name as
// a list of nothing, and its validator panics on it.
func (r introspectionTypeRef) named(coordinate string) (string, error) {
	if r.Name == "" {
		return "", fmt.Errorf("%s: the type reference names no type", coordinate)
	}
	return r.Name, nil
}

func (d introspectionDeprecation) directives() ast.DirectiveList {
	if !d.IsDeprecated {
		return nil
	}
	return ast.DirectiveList{appliedDirective("deprecated", "reason", d.DeprecationReason)}
}

// appliedDirective is @name, with the string argument named argument when value is not nil.
func appliedDirective(name, argument string, value *string) *ast.Directive {
	d := &ast.Directive{Name: name}
	if value != nil {
		d.Arguments = ast.ArgumentList{{Name: argument, Value: &ast.Value{Raw: *value, Kind: ast.StringValue}}}
	}
	return d
}
