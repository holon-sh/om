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
	return compile(t, generated)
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

const objectSDL = `
enum Role { ADMIN MEMBER }
scalar DateTime @specifiedBy(url: "https://scalars.graphql.org/andimarek/date-time")
"Opaque."
scalar Cursor

type User {
  id: ID!
  name: String
  age: Int
  score: Float
  admin: Boolean!
  role: Role
  tags: [String!]
  since: DateTime
  cursor: Cursor
  friends(first: Int): [User]
  best: User!
}

type Query { viewer: User! user(id: ID!): User users: [User!]! }
type Mutation { rename(name: String!): User }
`

const int32Schema = `"minimum": -2147483648, "maximum": 2147483647`

func TestResultSchemaOnObjects(t *testing.T) {
	api := load(t, objectSDL)
	for _, test := range []struct {
		name, operation, data string
		accept, reject        []string
	}{{
		name:      "leaves by type, keys by alias, null where the field is nullable",
		operation: `query Q { viewer { id handle: name age score admin role tags since cursor } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["viewer"], "properties": {
			"viewer": {"type": "object", "additionalProperties": false,
				"required": ["id", "handle", "age", "score", "admin", "role", "tags", "since", "cursor"], "properties": {
				"id":     {"type": "string"},
				"handle": {"type": ["string", "null"]},
				"age":    {"type": ["integer", "null"], ` + int32Schema + `},
				"score":  {"type": ["number", "null"]},
				"admin":  {"type": "boolean"},
				"role":   {"type": ["string", "null"], "examples": ["ADMIN", "MEMBER"]},
				"tags":   {"type": ["array", "null"], "items": {"type": "string"}},
				"since":  {"type": ["string", "null"], "format": "date-time"},
				"cursor": {"description": "Opaque."}}}}}`,
		accept: []string{
			`{"data": {"viewer": {"id": "1", "handle": "octocat", "age": 12, "score": 0.5, "admin": false, "role": "MEMBER", "tags": ["a"], "since": "2026-11-28T00:00:00Z", "cursor": {"opaque": true}}}}`,
			// An enum value added after compile still validates.
			`{"data": {"viewer": {"id": "1", "handle": null, "age": null, "score": null, "admin": true, "role": "OWNER", "tags": null, "since": null, "cursor": null}}}`,
		},
		reject: []string{
			`{"data": {"viewer": {"id": "1", "handle": null, "age": null, "score": null, "admin": null, "role": null, "tags": null, "since": null, "cursor": null}}}`,
			`{"data": {"viewer": {"id": 1, "handle": null, "age": null, "score": null, "admin": true, "role": null, "tags": null, "since": null, "cursor": null}}}`,
			`{"data": {"viewer": {"id": "1", "name": null, "age": null, "score": null, "admin": true, "role": null, "tags": null, "since": null, "cursor": null}}}`,
			`{"data": {"viewer": {"id": "1", "handle": null, "age": null, "score": null, "admin": true, "role": null, "tags": [null], "since": null, "cursor": null}}}`,
			`{"data": null}`,
		},
	}, {
		name:      "__typename is the name of the type it is selected on",
		operation: `query Q { __typename viewer { kind: __typename id } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["__typename", "viewer"], "properties": {
			"__typename": {"const": "Query"},
			"viewer": {"type": "object", "additionalProperties": false, "required": ["kind", "id"], "properties": {
				"kind": {"const": "User"},
				"id":   {"type": "string"}}}}}`,
		accept: []string{`{"data": {"__typename": "Query", "viewer": {"kind": "User", "id": "1"}}}`},
		reject: []string{`{"data": {"__typename": "Query", "viewer": {"kind": "Bot", "id": "1"}}}`, `{"data": {"__typename": null, "viewer": {"kind": "User", "id": "1"}}}`},
	}, {
		name:      "lists of objects, and objects within objects",
		operation: `query Q { users { friends(first: 2) { name } best { id } } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["users"], "properties": {
			"users": {"type": "array", "items": {"type": "object", "additionalProperties": false, "required": ["friends", "best"], "properties": {
				"friends": {"type": ["array", "null"], "items": {
					"type": ["object", "null"], "additionalProperties": false, "required": ["name"], "properties": {"name": {"type": ["string", "null"]}}}},
				"best": {"type": "object", "additionalProperties": false, "required": ["id"], "properties": {"id": {"type": "string"}}}}}}}}`,
		accept: []string{`{"data": {"users": []}}`, `{"data": {"users": [{"friends": [null, {"name": "a"}], "best": {"id": "1"}}, {"friends": null, "best": {"id": "2"}}]}}`},
		reject: []string{`{"data": {"users": [{"friends": null, "best": null}]}}`, `{"data": {"users": [null]}}`, `{"data": {"users": [{"friends": [{}], "best": {"id": "1"}}]}}`},
	}, {
		name: "fragments and inline fragments merge into the keys they select, and the selections under one key merge",
		operation: `query Q { viewer { id ...Named ... on User { age } ... { admin } best { id } } ...Best }
			fragment Named on User { id name }
			fragment Best on Query { viewer { best { name } } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["viewer"], "properties": {
			"viewer": {"type": "object", "additionalProperties": false, "required": ["id", "name", "age", "admin", "best"], "properties": {
				"id":    {"type": "string"},
				"name":  {"type": ["string", "null"]},
				"age":   {"type": ["integer", "null"], ` + int32Schema + `},
				"admin": {"type": "boolean"},
				"best":  {"type": "object", "additionalProperties": false, "required": ["id", "name"], "properties": {
					"id":   {"type": "string"},
					"name": {"type": ["string", "null"]}}}}}}}`,
	}, {
		name: "a key a variable @include or @skip may leave out is optional",
		operation: `query Q($with: Boolean!, $without: Boolean!) {
			viewer {
				id
				name @include(if: $with)
				age @skip(if: $without)
				score @include(if: true)
				admin @skip(if: true)
				role @include(if: $with)
				role
				... @include(if: $with) { tags }
				best @include(if: $with) { id }
				...Since @include(if: $with)
				...Since
				... @include(if: $with) { cursor @skip(if: $with) }
			}
			user(id: "1") @include(if: $with) { id }
			u: user(id: "1") { id }
			u: user(id: "1") @include(if: $without) { name }
			w: user(id: "2") @include(if: $with) { id }
			w: user(id: "2") @skip(if: $with) { name }
		}
		fragment Since on User { since }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["viewer", "u"], "properties": {
			"viewer": {"type": "object", "additionalProperties": false, "required": ["id", "score", "role", "since"], "properties": {
				"id":    {"type": "string"},
				"name":  {"type": ["string", "null"]},
				"age":   {"type": ["integer", "null"], ` + int32Schema + `},
				"score": {"type": ["number", "null"]},
				"role":  {"type": ["string", "null"], "examples": ["ADMIN", "MEMBER"]},
				"tags":  {"type": ["array", "null"], "items": {"type": "string"}},
				"best":  {"type": "object", "additionalProperties": false, "required": ["id"], "properties": {"id": {"type": "string"}}},
				"since": {"type": ["string", "null"], "format": "date-time"}}},
			"user": {"type": ["object", "null"], "additionalProperties": false, "required": ["id"], "properties": {"id": {"type": "string"}}},
			"u": {"type": ["object", "null"], "additionalProperties": false, "required": ["id"], "properties": {
				"id":   {"type": "string"},
				"name": {"type": ["string", "null"]}}},
			"w": {"type": ["object", "null"], "additionalProperties": false, "properties": {
				"id":   {"type": "string"},
				"name": {"type": ["string", "null"]}}}}}`,
		accept: []string{
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null}, "u": {"id": "1"}}}`,
			`{"data": {"viewer": {"id": "1", "name": "a", "age": 1, "score": 1, "role": null, "tags": null, "best": {"id": "2"}, "since": null}, "user": null, "u": {"id": "1", "name": null}, "w": {"id": "2"}}}`,
		},
		reject: []string{
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null, "admin": true}, "u": {"id": "1"}}}`,
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null, "cursor": null}, "u": {"id": "1"}}}`,
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null}}}`,
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null, "best": {}}, "u": {"id": "1"}}}`,
		},
	}, {
		name:      "a mutation selects on the mutation type",
		operation: `mutation M($name: String!) { __typename rename(name: $name) { __typename id } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["__typename", "rename"], "properties": {
			"__typename": {"const": "Mutation"},
			"rename": {"type": ["object", "null"], "additionalProperties": false, "required": ["__typename", "id"], "properties": {
				"__typename": {"const": "User"},
				"id":         {"type": "string"}}}}}`,
	}, {
		name:      "introspection fields select on the introspection types",
		operation: `query Q { __type(name: "User") { name kind } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["__type"], "properties": {
			"__type": {"type": ["object", "null"], "additionalProperties": false, "required": ["name", "kind"], "properties": {
				"name": {"type": ["string", "null"]},
				"kind": {"type": "string", "examples": ["SCALAR", "OBJECT", "INTERFACE", "UNION", "ENUM", "INPUT_OBJECT", "LIST", "NON_NULL"]}}}}}`,
		accept: []string{`{"data": {"__type": {"name": "User", "kind": "OBJECT"}}}`, `{"data": {"__type": null}}`},
	}} {
		t.Run(test.name, func(t *testing.T) {
			output := resultSchema(api, parse(t, api, test.operation))
			check(t, output["properties"].(map[string]any)["data"].(map[string]any), test.data)
			validates(t, compile(t, output), test.accept, test.reject)
		})
	}
}

// compile is generated compiled as JSON Schema 2020-12.
func compile(t *testing.T, generated map[string]any) *jsonschema.Schema {
	t.Helper()
	data, err := json.Marshal(generated)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := schema.Compiler{}.Compile(data)
	if err != nil {
		t.Fatalf("the schema does not compile: %v", err)
	}
	return compiled
}

const abstractSDL = `
interface Node { id: ID! }
interface Named implements Node { id: ID! name: String! }
type User implements Node & Named { id: ID! name: String! email: String }
type Bot implements Node & Named { id: ID! name: String! model: String! }
type Team implements Node { id: ID! size: Int! members: [Member!]! }
union Member = User | Bot
type Query { node(id: ID!): Node named: Named! members: [Member!]! }
`

func TestResultSchemaOnAbstractTypes(t *testing.T) {
	api := load(t, abstractSDL)
	for _, test := range []struct {
		name, operation, data string
		accept, reject        []string
	}{{
		name:      "an interface is one branch per possible object type, and one for a type added after compile",
		operation: `query Q { node(id: "1") { __typename id ... on User { email } ... on Bot { model } } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id", "model"], "properties": {
					"__typename": {"const": "Bot"}, "id": {"type": "string"}, "model": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id"], "properties": {
					"__typename": {"const": "Team"}, "id": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id", "email"], "properties": {
					"__typename": {"const": "User"}, "id": {"type": "string"}, "email": {"type": ["string", "null"]}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id"], "properties": {
					"__typename": {"type": "string", "not": {"enum": ["Bot", "Team", "User"]}}, "id": {"type": "string"}}},
				{"type": "null"}]}}}`,
		accept: []string{
			`{"data": {"node": {"__typename": "User", "id": "1", "email": null}}}`,
			`{"data": {"node": {"__typename": "Bot", "id": "2", "model": "m"}}}`,
			`{"data": {"node": {"__typename": "Team", "id": "3"}}}`,
			`{"data": {"node": {"__typename": "Robot", "id": "4"}}}`,
			`{"data": {"node": null}}`,
		},
		reject: []string{
			`{"data": {"node": {"__typename": "User", "id": "1"}}}`,
			`{"data": {"node": {"__typename": "Bot", "id": "2", "email": null}}}`,
			`{"data": {"node": {"__typename": "Robot", "id": "4", "model": "m"}}}`,
			`{"data": {"node": {"__typename": "Named", "id": "1", "name": "n"}}}`,
		},
	}, {
		name:      "possible types that collect the same fields share a branch",
		operation: `query Q { node(id: "1") { __typename ... on Named { name } } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["__typename", "name"], "properties": {
					"__typename": {"enum": ["Bot", "User"]}, "name": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {
					"__typename": {"const": "Team"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {
					"__typename": {"type": "string", "not": {"enum": ["Bot", "Team", "User"]}}}},
				{"type": "null"}]}}}`,
		accept: []string{`{"data": {"node": {"__typename": "Bot", "name": "b"}}}`, `{"data": {"node": {"__typename": "Team"}}}`},
		reject: []string{`{"data": {"node": {"__typename": "Team", "name": "t"}}}`, `{"data": {"node": {"__typename": "User"}}}`},
	}, {
		name:      "without __typename, a type added after compile may look like a known one, so they share the branch",
		operation: `query Q { node(id: "1") { id ... on Named { name } } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["id", "name"], "properties": {
					"id": {"type": "string"}, "name": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["id"], "properties": {
					"id": {"type": "string"}}},
				{"type": "null"}]}}}`,
	}, {
		name:      "a type added after compile meets the type conditions of the interfaces every possible type implements",
		operation: `query Q { named { __typename ... on Node { id } ... on Named { name } ... on User { email } } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["named"], "properties": {
			"named": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id", "name"], "properties": {
					"__typename": {"const": "Bot"}, "id": {"type": "string"}, "name": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id", "name", "email"], "properties": {
					"__typename": {"const": "User"}, "id": {"type": "string"}, "name": {"type": "string"}, "email": {"type": ["string", "null"]}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id", "name"], "properties": {
					"__typename": {"type": "string", "not": {"enum": ["Bot", "User"]}}, "id": {"type": "string"}, "name": {"type": "string"}}}]}}}`,
		accept: []string{`{"data": {"named": {"__typename": "Org", "id": "1", "name": "o"}}}`},
		reject: []string{`{"data": {"named": null}}`, `{"data": {"named": {"__typename": "Org", "id": "1"}}}`},
	}, {
		name:      "a union, with a fragment on another union member and keys optional per branch",
		operation: `query Q($full: Boolean!) { members { __typename ... on User { name email @include(if: $full) } ...Bot } } fragment Bot on Bot { name }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["members"], "properties": {
			"members": {"type": "array", "items": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["__typename", "name"], "properties": {
					"__typename": {"const": "Bot"}, "name": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "name"], "properties": {
					"__typename": {"const": "User"}, "name": {"type": "string"}, "email": {"type": ["string", "null"]}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {
					"__typename": {"type": "string", "not": {"enum": ["Bot", "User"]}}}}]}}}}`,
		accept: []string{`{"data": {"members": [{"__typename": "User", "name": "u"}, {"__typename": "User", "name": "u", "email": null}, {"__typename": "Bot", "name": "b"}, {"__typename": "Org"}]}}`},
		reject: []string{`{"data": {"members": [{"__typename": "Bot", "name": "b", "email": null}]}}`, `{"data": {"members": [{"__typename": "Org", "name": "o"}]}}`},
	}} {
		t.Run(test.name, func(t *testing.T) {
			output := resultSchema(api, parse(t, api, test.operation))
			check(t, output["properties"].(map[string]any)["data"].(map[string]any), test.data)
			validates(t, compile(t, output), test.accept, test.reject)
		})
	}
}

// TestViewer is the Viewer operation of om's design note against GitHub's schema: the input and output schemas an
// agent sees for it, whole.
func TestViewer(t *testing.T) {
	api := github(t)
	operation := parse(t, api, `
"""
The signed-in user's login and their most recently pushed repositories.
"""
query Viewer("How many repositories, at most 100." $count: Int = 10) {
  viewer {
    login
    repositories(first: $count, orderBy: {field: PUSHED_AT, direction: DESC}) {
      nodes { name url isPrivate }
    }
  }
}`)

	input, definitions := variablesSchema(api, operation)
	if len(definitions) != 0 {
		t.Errorf("definitions: %v", definitions)
	}
	check(t, input, `{"type": "object", "additionalProperties": false, "properties": {
		"count": {"description": "How many repositories, at most 100.", "type": "integer", `+int32Schema+`, "default": 10}}}`)

	output := check(t, resultSchema(api, operation), `{"type": "object", "additionalProperties": false, "required": ["data"], "properties": {
		"data": {"type": "object", "additionalProperties": false, "required": ["viewer"], "properties": {
			"viewer": {"type": "object", "additionalProperties": false, "required": ["login", "repositories"], "properties": {
				"login": {"type": "string"},
				"repositories": {"type": "object", "additionalProperties": false, "required": ["nodes"], "properties": {
					"nodes": {"type": ["array", "null"], "items": {"type": ["object", "null"], "additionalProperties": false,
						"required": ["name", "url", "isPrivate"], "properties": {
						"name":      {"type": "string"},
						"url":       {"description": "An RFC 3986, RFC 3987, and RFC 6570 (level 4) compliant URI string."},
						"isPrivate": {"type": "boolean"}}}}}}}}}},
		"errors": {
			"description": "Present when the result is partial. Each error names the path of a field that failed: data is null there, or at the nearest nullable field above it.",
			"type": "array", "minItems": 1, "items": {"type": "object", "additionalProperties": false, "required": ["message"], "properties": {
				"message":    {"type": "string"},
				"path":       {"type": "array", "items": {"type": ["string", "integer"]}},
				"extensions": {"type": "object"}}}},
		"extensions": {"description": "What the API reports beside the data, such as query cost or rate-limit state.", "type": "object"}}}`)

	validates(t, output, []string{
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": [{"name": "Hello-World", "url": "https://github.com/octocat/Hello-World", "isPrivate": false}]}}}}`,
		// A partial result: GitHub nulled the repository whose url failed, and says where.
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": [null]}}},
		  "errors": [{"message": "Something went wrong.", "path": ["viewer", "repositories", "nodes", 0, "url"], "extensions": {"code": "INTERNAL"}}],
		  "extensions": {"cost": {"requestedQueryCost": 2}}}`,
	}, []string{
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": [{"name": "Hello-World", "isPrivate": false}]}}}}`,
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": [{"name": "Hello-World", "url": "https://github.com/octocat/Hello-World", "isPrivate": false, "id": "R_1"}]}}}}`,
		`{"data": null, "errors": [{"message": "Bad credentials"}]}`,
		`{"errors": [{"message": "Bad credentials"}]}`,
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": []}}}, "errors": []}`,
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": []}}}, "errors": [{"message": "x", "locations": [{"line": 1, "column": 2}]}]}`,
		`{"data": {"viewer": {"login": "octocat", "repositories": {"nodes": []}}}, "extensions": "cost"}`,
	})
}
