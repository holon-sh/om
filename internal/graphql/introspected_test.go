package graphql

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
)

// schema.graphql-js.json is what graphql-js 17.1.0 answers getIntrospectionQuery, with every option on, for
// schema.graphql:
//
//	const schema = buildSchema(sdl)
//	graphqlSync({schema, source: getIntrospectionQuery({descriptions: true, specifiedByUrl: true,
//		directiveIsRepeatable: true, schemaDescription: true, inputValueDeprecation: true, oneOf: true})})
//
// TestIntrospect reads the other form, {"__schema": ...}, which Introspect returns.
func TestBuildSchemaFromGraphQLJS(t *testing.T) {
	got, err := buildSchema([]byte(readFile(t, "testdata/schema.graphql-js.json")))
	if err != nil {
		t.Fatal(err)
	}
	assertSameSchema(t, got, sdlSchema(t, readFile(t, "testdata/schema.graphql")))
}

func TestBuildSchemaRefusesMalformedResults(t *testing.T) {
	object := func(fields string) string {
		return `{"kind": "OBJECT", "name": "Query", "fields": [` + fields + `]}`
	}
	field := func(typ string) string { return `{"name": "a", "type": ` + typ + `}` }
	argument := func(defaultValue string) string {
		value, _ := json.Marshal(defaultValue)
		return object(`{"name": "a", "type": {"kind": "SCALAR", "name": "Int"},
			"args": [{"name": "x", "type": {"kind": "SCALAR", "name": "Int"}, "defaultValue": ` + string(value) + `}]}`)
	}
	schema := func(types ...string) string {
		return `{"__schema": {"queryType": {"name": "Query"}, "types": [` + strings.Join(types, ",") + `]}}`
	}
	for _, test := range []struct{ name, data, says string }{
		{"null data with errors", `{"data": null, "errors": [{"message": "introspection is disabled"}]}`, ""},
		{"no query type", `{"__schema": {"types": []}}`, ""},
		{"unknown kind", schema(`{"kind": "TABLE", "name": "Query"}`), ""},
		// The error names where the reference is, in a schema of thousands of types.
		{"cut-off type reference", schema(object(field(`{"kind": "LIST", "name": null}`))),
			"introspection result: Query.a: the type reference is cut off"},
		{"empty type name", schema(object(field(`{"kind": "SCALAR", "name": ""}`))), ""},
		{"default is two arguments", schema(argument(`1, y: Int = 2`)), ""},
		{"default is a variable", schema(argument(`$v`)), ""},
		{"default carries directive", schema(argument(`1 @deprecated`)), ""},
		// gqlparser validates the rest. Its error carries no position: a built definition has none to point at.
		{"undeclared type", schema(object(field(`{"kind": "OBJECT", "name": "Missing"}`))),
			"introspection result: Undefined type Missing."},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema, err := buildSchema([]byte(test.data))
			if err == nil {
				t.Fatalf("built a schema: %s", printSchema(schema))
			}
			if !strings.Contains(err.Error(), test.says) {
				t.Fatalf("error: %v, want %q", err, test.says)
			}
		})
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// sdlSchema is the schema gqlparser loads from sdl: what a schema built from an introspection result must equal.
func sdlSchema(t *testing.T, sdl string) *ast.Schema {
	t.Helper()
	schema, err := gqlparser.LoadSchema(&ast.Source{Name: "schema.graphql", Input: sdl})
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// assertSameSchema compares got and want as SDL, which shows every definition with its description, directives and
// default values, and then compares what SDL does not show: the schema's description and the possible types and
// implementations, in order.
func assertSameSchema(t *testing.T, got, want *ast.Schema) {
	t.Helper()
	if got, want := printSchema(got), printSchema(want); got != want {
		t.Fatalf("SDL differs\ngot:\n%s\nwant:\n%s", got, want)
	}
	if got.Description != want.Description {
		t.Fatalf("description: %q, want %q", got.Description, want.Description)
	}
	names := func(m map[string][]*ast.Definition) map[string][]string {
		out := map[string][]string{}
		for key, definitions := range m {
			for _, d := range definitions {
				out[key] = append(out[key], d.Name)
			}
		}
		return out
	}
	if got, want := names(got.PossibleTypes), names(want.PossibleTypes); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("possible types: %v, want %v", got, want)
	}
	if got, want := names(got.Implements), names(want.Implements); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("implementations: %v, want %v", got, want)
	}
}

func printSchema(schema *ast.Schema) string {
	var b bytes.Buffer
	formatter.NewFormatter(&b).FormatSchema(schema)
	return b.String()
}
