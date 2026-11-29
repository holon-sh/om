package graphql

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/holon-sh/om/internal/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/vektah/gqlparser/v2/ast"
)

// The tests in this file are the contract of om's GraphQL-to-JSON-Schema mapping: each names the schema an operation
// produces, checks that the schema compiles as JSON Schema 2020-12, and, where it adds confidence, that values the
// operation accepts or returns validate while wrong ones do not.

const inputSDL = `
"An ISO 8601 date-time."
scalar DateTime @specifiedBy(url: "https://scalars.graphql.org/andimarek/date-time")
scalar Day @specifiedBy(url: "https://scalars.graphql.org/andimarek/local-date.html")
"Arbitrary JSON."
scalar JSON
scalar Money @specifiedBy(url: "https://example.com/money")

"Which way to sort."
enum Direction { ASC DESC }
enum State { OPEN CLOSED }

"Filters for widgets."
input Filter {
  "Widgets with this name."
  name: String
  "Widgets in this state."
  state: State!
  limit: Int = 20
  "All of these filters."
  and: [Filter!]
}

"Finds one widget."
input By @oneOf { id: ID name: String }

type Widget { id: ID! name: String }

type Query {
  scalars(i: Int, f: Float, s: String, b: Boolean, id: ID): Int
  list(ids: [ID!], tags: [String]): Int
  widgets(filter: Filter, direction: Direction = ASC): [Widget!]!
  widget(by: By!): Widget
  custom(since: DateTime, on: Day, data: JSON, price: Money): Int
  described("How many, at most 100." first: Int, "A cursor." after: String, "Also a count." count: Int, filter: Filter): Int
}
`

func TestVariablesSchema(t *testing.T) {
	api := load(t, inputSDL)
	for _, test := range []struct {
		name, operation, want string
		accept, reject        []string
	}{{
		name:      "built-in scalars",
		operation: `query Q($i: Int!, $f: Float!, $s: String!, $b: Boolean!, $id: ID!) { scalars(i: $i, f: $f, s: $s, b: $b, id: $id) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["i", "f", "s", "b", "id"], "properties": {
			"i":  {"type": "integer", "minimum": -2147483648, "maximum": 2147483647},
			"f":  {"type": "number"},
			"s":  {"type": "string"},
			"b":  {"type": "boolean"},
			"id": {"type": ["string", "integer"]}}}`,
		accept: []string{`{"i": 2147483647, "f": 1.5, "s": "", "b": false, "id": 7}`, `{"i": -2147483648, "f": 1, "s": "x", "b": true, "id": "7"}`},
		reject: []string{`{"i": 2147483648, "f": 1.5, "s": "", "b": false, "id": 7}`, `{"i": 1, "f": 1.5, "s": "", "b": false, "id": 1.5}`,
			`{"i": 1, "f": 1.5, "s": "", "b": false}`, `{"i": 1, "f": 1.5, "s": "", "b": false, "id": 7, "extra": 1}`,
			`{"i": null, "f": 1.5, "s": "", "b": false, "id": 7}`},
	}, {
		name:      "nullable and defaulted variables",
		operation: `query Q($i: Int, $f: Float = 1.5, $s: String! = "a \"quote\"", $id: ID = 7) { scalars(i: $i, f: $f, s: $s, id: $id) }`,
		want: `{"type": "object", "additionalProperties": false, "properties": {
			"i":  {"type": ["integer", "null"], "minimum": -2147483648, "maximum": 2147483647},
			"f":  {"type": "number", "default": 1.5},
			"s":  {"type": "string", "default": "a \"quote\""},
			"id": {"type": ["string", "integer"], "default": 7}}}`,
		accept: []string{`{}`, `{"i": null}`},
		reject: []string{`{"f": null}`, `{"s": null}`, `{"id": null}`},
	}, {
		name:      "lists",
		operation: `query Q($ids: [ID!]!, $tags: [String] = []) { list(ids: $ids, tags: $tags) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["ids"], "properties": {
			"ids":  {"type": "array", "items": {"type": ["string", "integer"]}},
			"tags": {"type": "array", "items": {"type": ["string", "null"]}, "default": []}}}`,
		accept: []string{`{"ids": []}`, `{"ids": ["a", 1], "tags": ["x", null]}`},
		reject: []string{`{"ids": "a"}`, `{"ids": [null]}`, `{"ids": [], "tags": "x"}`},
	}, {
		name:      "enums and input objects are definitions, and input objects may recurse",
		operation: `query Q($filter: Filter, $direction: Direction = DESC) { widgets(filter: $filter, direction: $direction) { id } }`,
		want: `{"type": "object", "additionalProperties": false, "properties": {
			"filter":    {"anyOf": [{"$ref": "#/$defs/Filter"}, {"type": "null"}]},
			"direction": {"$ref": "#/$defs/Direction", "default": "DESC"}},
		"$defs": {
			"Direction": {"type": "string", "enum": ["ASC", "DESC"], "description": "Which way to sort."},
			"State":     {"type": "string", "enum": ["OPEN", "CLOSED"]},
			"Filter": {"type": "object", "description": "Filters for widgets.", "additionalProperties": false, "required": ["state"], "properties": {
				"name":  {"type": ["string", "null"], "description": "Widgets with this name."},
				"state": {"$ref": "#/$defs/State", "description": "Widgets in this state."},
				"limit": {"type": ["integer", "null"], "minimum": -2147483648, "maximum": 2147483647, "default": 20},
				"and":   {"type": ["array", "null"], "items": {"$ref": "#/$defs/Filter"}, "description": "All of these filters."}}}}}`,
		accept: []string{`{}`, `{"filter": null}`, `{"filter": {"state": "OPEN", "limit": null, "and": [{"state": "CLOSED", "name": null}]}}`},
		reject: []string{`{"direction": null}`, `{"direction": "UP"}`, `{"filter": {"name": "x"}}`, `{"filter": {"state": "OPEN", "and": [null]}}`,
			`{"filter": {"state": "OPEN", "extra": 1}}`},
	}, {
		name:      "a OneOf input object takes exactly one non-null field",
		operation: `query Q($by: By!) { widget(by: $by) { id } }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["by"], "properties": {"by": {"$ref": "#/$defs/By"}},
		"$defs": {"By": {"type": "object", "description": "Finds one widget.", "additionalProperties": false, "minProperties": 1, "maxProperties": 1,
			"properties": {"id": {"type": ["string", "integer"]}, "name": {"type": "string"}}}}}`,
		accept: []string{`{"by": {"id": "1"}}`, `{"by": {"name": "x"}}`},
		reject: []string{`{"by": {}}`, `{"by": {"id": "1", "name": "x"}}`, `{"by": {"id": null}}`, `{"by": {"code": "x"}}`},
	}, {
		name:      "custom scalars by their @specifiedBy URL, else anything with their description",
		operation: `query Q($since: DateTime, $on: Day!, $data: JSON, $price: Money!) { custom(since: $since, on: $on, data: $data, price: $price) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["on", "price"], "properties": {
			"since": {"type": ["string", "null"], "format": "date-time"},
			"on":    {"type": "string", "format": "date"},
			"data":  {"description": "Arbitrary JSON."},
			"price": {}}}`,
		accept: []string{`{"on": "2026-11-28", "price": {"amount": 1}, "data": null}`},
		reject: []string{`{"on": 20261128, "price": 1}`, `{"on": "2026-11-28"}`},
	}, {
		name: "a variable's description is its own, else that of the one argument every use passes it to",
		operation: `query Q(
			"Its own words." $own: Int,
			$first: Int,
			$after: String,
			$twice: Int,
			$two: Int,
			$nested: String,
			$mixed: String,
			$flag: Boolean!
		) {
			a: described(first: $first, count: $twice, filter: {name: $nested, state: OPEN}) @include(if: $flag)
			b: described(first: $own, count: $twice, after: $mixed)
			c: described(first: $two, filter: {name: $mixed, state: OPEN})
			d: described(count: $two)
			...F
		}
		fragment F on Query { e: described(after: $after) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["flag"], "properties": {
			"own":    {"type": ["integer", "null"], "minimum": -2147483648, "maximum": 2147483647, "description": "Its own words."},
			"first":  {"type": ["integer", "null"], "minimum": -2147483648, "maximum": 2147483647, "description": "How many, at most 100."},
			"after":  {"type": ["string", "null"], "description": "A cursor."},
			"twice":  {"type": ["integer", "null"], "minimum": -2147483648, "maximum": 2147483647, "description": "Also a count."},
			"two":    {"type": ["integer", "null"], "minimum": -2147483648, "maximum": 2147483647},
			"nested": {"type": ["string", "null"]},
			"mixed":  {"type": ["string", "null"]},
			"flag":   {"type": "boolean", "description": "Included when true."}}}`,
	}} {
		t.Run(test.name, func(t *testing.T) {
			input, definitions := variablesSchema(api, parse(t, api, test.operation))
			if len(definitions) != 0 {
				input["$defs"] = definitions
			}
			compiled := check(t, input, test.want)
			validates(t, compiled, test.accept, test.reject)
		})
	}
}

// load is the schema SDL describes.
func load(t *testing.T, sdl string) *ast.Schema {
	t.Helper()
	api, err := loadSchema([]byte(sdl))
	if err != nil {
		t.Fatal(err)
	}
	return api
}

// parse is the one operation of document, as the compile step keeps it: validated against api.
func parse(t *testing.T, api *ast.Schema, document string) *ast.OperationDefinition {
	t.Helper()
	kept, omitted, err := operations(api, map[string][]byte{"operation.graphql": []byte(document)})
	if err != nil || len(omitted) != 0 || len(kept) != 1 {
		t.Fatalf("kept %d operations, omitted %v, error %v", len(kept), omitted, err)
	}
	return kept[0].definition
}

// check fails unless generated is the schema want and compiles as JSON Schema 2020-12, and returns it compiled.
func check(t *testing.T, generated map[string]any, want string) *jsonschema.Schema {
	t.Helper()
	got, err := json.Marshal(generated)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("want: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		var indented bytes.Buffer
		json.Indent(&indented, got, "", "  ")
		t.Errorf("schema:\n%s", indented.String())
	}
	compiled, err := schema.Compiler{}.Compile(got)
	if err != nil {
		t.Fatalf("the schema does not compile: %v", err)
	}
	return compiled
}

// validates fails unless compiled accepts every instance of accept and rejects every instance of reject.
func validates(t *testing.T, compiled *jsonschema.Schema, accept, reject []string) {
	t.Helper()
	for _, instances := range []struct {
		values []string
		valid  bool
	}{{accept, true}, {reject, false}} {
		for _, text := range instances.values {
			value, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			if err := compiled.Validate(value); (err == nil) != instances.valid {
				t.Errorf("%s: valid is %v, want %v (%v)", text, err == nil, instances.valid, err)
			}
		}
	}
}
