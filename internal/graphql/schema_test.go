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
  tags: [String] = "new"
  seed: Filter = {state: OPEN, tags: "seeded"}
}

"Finds one widget."
input By @oneOf { id: ID name: String json: JSON }

directive @tag(name: String) on FRAGMENT_DEFINITION

type Query {
  scalars(i: Int, f: Float, s: String, b: Boolean, id: ID): Int
  list(ids: [ID!], tags: [String], counts: [Int], grid: [[Int]], none: [Int], deep: [[Int]]): Int
  widgets(filter: Filter, direction: Direction, preset: Filter): Int
  widget(by: By!): Int
  custom(since: DateTime, on: Day, data: JSON, price: Money): Int
  described("How many, at most 100." first: Int, "A cursor." after: String, "Also a count." count: Int, "Which widgets." filter: Filter): Int
  more("How many, at most 100." first: Int): Int
}
`

// int32Schema is the range of a GraphQL Int.
const int32Schema = `"minimum": -2147483648, "maximum": 2147483647`

func TestVariablesSchema(t *testing.T) {
	api := load(t, inputSDL)
	for _, test := range []struct {
		name, operation, want string
		accept, reject        []string
	}{{
		name:      "nullable and defaulted variables",
		operation: `query Q($i: Int, $f: Float = 1.5, $s: String! = "a \"quote\"", $id: ID, $b: Boolean = null) { scalars(i: $i, f: $f, s: $s, id: $id, b: $b) }`,
		want: `{"type": "object", "additionalProperties": false, "properties": {
			"i":  {"type": ["integer", "null"], ` + int32Schema + `},
			"f":  {"type": "number", "default": 1.5},
			"s":  {"type": "string", "default": "a \"quote\""},
			"id": {"type": ["string", "integer", "null"]},
			"b":  {"type": ["boolean", "null"], "default": null}}}`,
		accept: []string{`{}`, `{"i": null, "id": 7}`, `{"b": null, "id": "7"}`},
		reject: []string{`{"f": null}`, `{"i": 2147483648}`, `{"id": 1.5}`, `{"other": 1}`},
	}, {
		name: "lists",
		operation: `query Q($ids: [ID!]!, $tags: [String] = [], $one: [Int] = 1, $grid: [[Int]] = [1], $none: [Int] = null, $deep: [[Int]] = 1) {
			list(ids: $ids, tags: $tags, counts: $one, grid: $grid, none: $none, deep: $deep)
		}`,
		want: `{"type": "object", "additionalProperties": false, "required": ["ids"], "properties": {
			"ids":  {"type": "array", "items": {"type": ["string", "integer"]}},
			"tags": {"type": "array", "items": {"type": ["string", "null"]}, "default": []},
			"one":  {"type": "array", "items": {"type": ["integer", "null"], ` + int32Schema + `}, "default": [1]},
			"grid": {"type": "array", "items": {"type": ["array", "null"], "items": {"type": ["integer", "null"], ` + int32Schema + `}}, "default": [[1]]},
			"none": {"type": ["array", "null"], "items": {"type": ["integer", "null"], ` + int32Schema + `}, "default": null},
			"deep": {"type": "array", "items": {"type": ["array", "null"], "items": {"type": ["integer", "null"], ` + int32Schema + `}}, "default": [[1]]}}}`,
		accept: []string{`{"ids": []}`, `{"ids": ["a", 1], "tags": ["x", null]}`},
		reject: []string{`{"ids": "a"}`, `{"ids": [null]}`},
	}, {
		name: "enums and input objects are definitions, and input objects may recurse",
		operation: `query Q($filter: Filter, $direction: Direction = DESC, $preset: Filter = {state: OPEN, tags: "mine"}) {
			widgets(filter: $filter, direction: $direction, preset: $preset)
		}`,
		want: `{"type": "object", "additionalProperties": false, "properties": {
			"filter":    {"anyOf": [{"$ref": "#/$defs/Filter"}, {"type": "null"}]},
			"direction": {"$ref": "#/$defs/Direction", "default": "DESC"},
			"preset":    {"$ref": "#/$defs/Filter", "default": {"state": "OPEN", "tags": ["mine"]}}},
		"$defs": {
			"Direction": {"type": "string", "enum": ["ASC", "DESC"], "description": "Which way to sort."},
			"State":     {"type": "string", "enum": ["OPEN", "CLOSED"]},
			"Filter": {"type": "object", "description": "Filters for widgets.", "additionalProperties": false, "required": ["state"], "properties": {
				"name":  {"type": ["string", "null"], "description": "Widgets with this name."},
				"state": {"$ref": "#/$defs/State", "description": "Widgets in this state."},
				"limit": {"type": ["integer", "null"], ` + int32Schema + `, "default": 20},
				"and":   {"type": ["array", "null"], "items": {"$ref": "#/$defs/Filter"}, "description": "All of these filters."},
				"tags":  {"type": ["array", "null"], "items": {"type": ["string", "null"]}, "default": ["new"]},
				"seed":  {"anyOf": [{"$ref": "#/$defs/Filter"}, {"type": "null"}], "default": {"state": "OPEN", "tags": ["seeded"]}}}}}}`,
		accept: []string{`{}`, `{"filter": null}`, `{"filter": {"state": "OPEN", "limit": null, "and": [{"state": "CLOSED", "name": null}]}}`},
		reject: []string{`{"direction": "UP"}`, `{"filter": {"name": "x"}}`, `{"filter": {"state": "OPEN", "and": [null]}}`},
	}, {
		name:      "a OneOf input object takes exactly one non-null field",
		operation: `query Q($by: By!) { widget(by: $by) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["by"], "properties": {"by": {"$ref": "#/$defs/By"}},
		"$defs": {"By": {"type": "object", "description": "Finds one widget.", "additionalProperties": false, "minProperties": 1, "maxProperties": 1,
			"properties": {"id": {"type": ["string", "integer"]}, "name": {"type": "string"}, "json": {"description": "Arbitrary JSON.", "not": {"type": "null"}}}}}}`,
		accept: []string{`{"by": {"id": "1"}}`, `{"by": {"name": "x"}}`},
		reject: []string{`{"by": {}}`, `{"by": {"id": "1", "name": "x"}}`, `{"by": {"id": null}}`, `{"by": {"json": null}}`},
	}, {
		name:      "custom scalars by their @specifiedBy URL, else anything with their description, null only where nullable",
		operation: `query Q($since: DateTime, $on: Day!, $data: JSON, $price: Money!) { custom(since: $since, on: $on, data: $data, price: $price) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["on", "price"], "properties": {
			"since": {"type": ["string", "null"], "format": "date-time"},
			"on":    {"type": "string", "format": "date"},
			"data":  {"description": "Arbitrary JSON."},
			"price": {"not": {"type": "null"}}}}`,
		accept: []string{`{"on": "2026-11-28", "price": {"amount": 1}, "data": null}`},
		reject: []string{`{"on": 20261128, "price": 1}`, `{"on": "2026-11-28", "price": null}`},
	}, {
		name: "a variable's description is its own, else that of the arguments every use passes it to",
		operation: `query Q(
			"Its own words." $own: Int,
			$first: Int,
			$after: String,
			$twice: Int,
			$two: Int,
			$nested: String,
			$mixed: String,
			$tagged: String,
			$flag: Boolean!
		) {
			a: described(first: $first, count: $twice, filter: {name: $nested, state: OPEN}) @include(if: $flag)
			b: described(first: $own, count: $twice, after: $mixed)
			c: described(first: $two, filter: {name: $mixed, state: OPEN})
			... { d: described(count: $two) }
			m: more(first: $first)
			...F
		}
		fragment F on Query @tag(name: $tagged) { e: described(after: $after) f: described(after: $tagged) }`,
		want: `{"type": "object", "additionalProperties": false, "required": ["flag"], "properties": {
			"own":    {"type": ["integer", "null"], ` + int32Schema + `, "description": "Its own words."},
			"first":  {"type": ["integer", "null"], ` + int32Schema + `, "description": "How many, at most 100."},
			"after":  {"type": ["string", "null"], "description": "A cursor."},
			"twice":  {"type": ["integer", "null"], ` + int32Schema + `, "description": "Also a count."},
			"two":    {"type": ["integer", "null"], ` + int32Schema + `},
			"nested": {"type": ["string", "null"]},
			"mixed":  {"type": ["string", "null"]},
			"tagged": {"type": ["string", "null"]},
			"flag":   {"type": "boolean", "description": "Included when true."}}}`,
	}} {
		t.Run(test.name, func(t *testing.T) {
			inputs := inputSchemas{api: api, definitions: map[string]map[string]any{}}
			input := variablesSchema(inputs, parse(t, api, test.operation))
			if len(inputs.definitions) != 0 {
				input["$defs"] = inputs.definitions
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
	if !reflect.DeepEqual(decode(t, string(got)), decode(t, want)) {
		var indented bytes.Buffer
		json.Indent(&indented, got, "", "  ")
		t.Errorf("schema:\n%s", indented.String())
	}
	return compile(t, got)
}

// validates fails unless compiled accepts every instance of accept and rejects every instance of reject.
func validates(t *testing.T, compiled *jsonschema.Schema, accept, reject []string) {
	t.Helper()
	for _, instances := range []struct {
		values []string
		valid  bool
	}{{accept, true}, {reject, false}} {
		for _, text := range instances.values {
			if err := compiled.Validate(decode(t, text)); (err == nil) != instances.valid {
				t.Errorf("%s: valid is %v, want %v (%v)", text, err == nil, instances.valid, err)
			}
		}
	}
}

const objectSDL = `
enum Role { ADMIN MEMBER }
scalar DateTime @specifiedBy(url: "https://scalars.graphql.org/andimarek/date-time")

type User {
  id: ID!
  name: String
  age: Int
  score: Float
  admin: Boolean!
  role: Role
  tags: [String!]
  since: DateTime
  cursor: String
  best: User!
}

type Query { viewer: User! user(id: ID!): User }
type Mutation { rename(name: String!): User }
`

// resultCase is an operation, the data schema its output schema holds, and response bodies that do and do not
// validate against the output schema.
type resultCase struct {
	name, operation, data string
	accept, reject        []string
}

func testResultSchema(t *testing.T, sdl string, tests []resultCase) {
	t.Helper()
	api := load(t, sdl)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := resultSchema(api, parse(t, api, test.operation))
			check(t, output["properties"].(map[string]any)["data"].(map[string]any), test.data)
			validates(t, compile(t, []byte(marshal(output))), test.accept, test.reject)
		})
	}
}

func TestResultSchemaOnObjects(t *testing.T) {
	testResultSchema(t, objectSDL, []resultCase{{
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
			x: user(id: "3") { ...Id ...Name @include(if: $with) }
			y: user(id: "3") { ...Id @include(if: $with) ...Name }
			v: user(id: "4") @include(if: $with) { id }
			v: user(id: "4") @include(if: $without) { id }
		}
		fragment Since on User { since }
		fragment Id on User { best { id } }
		fragment Name on User { best { name } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["viewer", "u", "x", "y"], "properties": {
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
				"name": {"type": ["string", "null"]}}},
			"x": {"type": ["object", "null"], "additionalProperties": false, "required": ["best"], "properties": {
				"best": {"type": "object", "additionalProperties": false, "required": ["id"], "properties": {
					"id":   {"type": "string"},
					"name": {"type": ["string", "null"]}}}}},
			"y": {"type": ["object", "null"], "additionalProperties": false, "required": ["best"], "properties": {
				"best": {"type": "object", "additionalProperties": false, "required": ["name"], "properties": {
					"id":   {"type": "string"},
					"name": {"type": ["string", "null"]}}}}},
			"v": {"type": ["object", "null"], "additionalProperties": false, "required": ["id"], "properties": {"id": {"type": "string"}}}}}`,
		accept: []string{
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null}, "u": {"id": "1"}, "x": null, "y": null}}`,
			`{"data": {"viewer": {"id": "1", "name": "a", "age": 1, "score": 1, "role": null, "tags": null, "best": {"id": "2"}, "since": null}, "user": null, "u": {"id": "1", "name": null}, "w": {"id": "2"},
			  "x": {"best": {"id": "3"}}, "y": {"best": {"name": null}}}}`,
		},
		reject: []string{
			`{"data": {"viewer": {"id": "1", "score": 1, "role": null, "since": null}, "u": {"id": "1"}, "x": {"best": {"id": "3"}}, "y": {"best": {"id": "3"}}}}`,
		},
	}, {
		name:      "a mutation selects on the mutation type, and __typename is the name of the type it is selected on",
		operation: `mutation M($name: String!) { __typename rename(name: $name) { kind: __typename id } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["__typename", "rename"], "properties": {
			"__typename": {"const": "Mutation"},
			"rename": {"type": ["object", "null"], "additionalProperties": false, "required": ["kind", "id"], "properties": {
				"kind": {"const": "User"},
				"id":   {"type": "string"}}}}}`,
		accept: []string{`{"data": {"__typename": "Mutation", "rename": {"kind": "User", "id": "1"}}}`},
		reject: []string{`{"data": {"__typename": "Mutation", "rename": {"kind": "Bot", "id": "1"}}}`, `{"data": {"__typename": null, "rename": null}}`},
	}})
}

// decode is the JSON value text holds.
func decode(t *testing.T, text string) any {
	t.Helper()
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return value
}

// compile is generated compiled as JSON Schema 2020-12.
func compile(t *testing.T, data []byte) *jsonschema.Schema {
	t.Helper()
	compiler := schema.NewCompiler()
	if err := compiler.AddResource("urn:om:schema", decode(t, string(data))); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile("urn:om:schema")
	if err != nil {
		t.Fatalf("the schema does not compile: %v", err)
	}
	return compiled
}

const abstractSDL = `
interface Node { id: ID! }
interface Named implements Node { id: ID! name: String friend: Node pals: [Node!]! }
type User implements Node & Named { id: ID! name: String! email: String friend: Node pals: [Node!]! }
type Bot implements Node & Named { id: ID! name: String! friend: Node pals: [Node!]! }
type Team implements Node & Owned { id: ID! pals: [OwnedMember!]! }
union Member = User | Bot
type OwnedOnly { handle: String! }
union OwnedMember = Bot | OwnedOnly
interface Owned { pals: [OwnedMember!]! }
type Query { node(id: ID!): Node named: Named! members: [Member!]! }
`

// friendSchema is friend { ...Name } on Node, Name being a fragment on Named: name is required of Bot and User, absent from Team, and
// optional for a type added after compile, whichever value friend is selected on.
const friendSchema = `{"anyOf": [
	{"type": "object", "additionalProperties": false, "required": ["name"], "properties": {"name": {"type": "string"}}},
	{"type": "object", "additionalProperties": false, "properties": {}},
	{"type": "object", "additionalProperties": false, "properties": {"name": {"type": ["string", "null"]}}},
	{"type": "null"}]}`

// nodeFriendBranches are the branches of pals { __typename ... on Team { id } } on Node; botFriend and
// unknownOwnedFriend are branches of pals { __typename ... on OwnedOnly { handle } } on OwnedMember.
const (
	nodeFriendBranches = `
		{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {"__typename": {"enum": ["Bot", "User"]}}},
		{"type": "object", "additionalProperties": false, "required": ["__typename", "id"], "properties": {"__typename": {"const": "Team"}, "id": {"type": "string"}}},
		{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {"__typename": {"type": "string", "not": {"enum": ["Bot", "Team", "User"]}}}}`
	botFriend          = `{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {"__typename": {"const": "Bot"}}}`
	unknownOwnedFriend = `{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {"__typename": {"type": "string", "not": {"enum": ["Bot", "OwnedOnly"]}}}}`
)

func TestResultSchemaOnAbstractTypes(t *testing.T) {
	testResultSchema(t, abstractSDL, []resultCase{{
		name: "an interface is one branch per possible object type, shared by types that collect the same fields, and one " +
			"for a type added after compile, which may implement another interface but is no known object type",
		operation: `query Q { node(id: "1") { __typename ... on Named { name friend { ...Name } } ... on Team { id } } } fragment Name on Named { name }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["__typename", "name", "friend"], "properties": {
					"__typename": {"enum": ["Bot", "User"]}, "name": {"type": "string"}, "friend": ` + friendSchema + `}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "id"], "properties": {
					"__typename": {"const": "Team"}, "id": {"type": "string"}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {
					"__typename": {"type": "string", "not": {"enum": ["Bot", "Team", "User"]}}, "name": {"type": ["string", "null"]},
					"friend": ` + friendSchema + `}},
				{"type": "null"}]}}}`,
		accept: []string{
			`{"data": {"node": {"__typename": "Bot", "name": "b", "friend": null}}}`,
			`{"data": {"node": {"__typename": "Team", "id": "1"}}}`,
			// Org, added after compile, implements Node & Named, and its friend is another Org that does too.
			`{"data": {"node": {"__typename": "Org", "name": "o", "friend": {"name": "p"}}}}`,
			`{"data": {"node": {"__typename": "Robot"}}}`,
		},
		reject: []string{
			`{"data": {"node": {"__typename": "Team", "name": "t"}}}`,
			`{"data": {"node": {"__typename": "User"}}}`,
			`{"data": {"node": {"__typename": "Org", "id": "1"}}}`,
		},
	}, {
		name:      "without __typename, a type added after compile may look like every known one, and branches that are one schema are one",
		operation: `query Q { node(id: "1") { id } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"type": ["object", "null"], "additionalProperties": false, "required": ["id"], "properties": {"id": {"type": "string"}}}}}`,
	}, {
		name: "a key a type added after compile has only under other interfaces is any of the types they declare it with, whole",
		operation: `query Q {
			node(id: "1") {
				__typename
				... on Named { pals { __typename ... on Team { id } } }
				...Friendly
				... on Owned { pals { __typename ... on OwnedOnly { handle } } }
			}
		}
			fragment Friendly on Named { pals { __typename } }`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["__typename", "pals"], "properties": {
					"__typename": {"enum": ["Bot", "User"]}, "pals": {"type": "array", "items": {"anyOf": [` + nodeFriendBranches + `]}}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename", "pals"], "properties": {
					"__typename": {"const": "Team"}, "pals": {"type": "array", "items": {"anyOf": [` + botFriend + `,
						{"type": "object", "additionalProperties": false, "required": ["__typename", "handle"], "properties": {"__typename": {"const": "OwnedOnly"}, "handle": {"type": "string"}}},
						` + unknownOwnedFriend + `]}}}},
				{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {
					"__typename": {"type": "string", "not": {"enum": ["Bot", "Team", "User"]}},
					"pals": {"anyOf": [
						{"type": "array", "items": {"anyOf": [` + strings.Replace(nodeFriendBranches, `["__typename", "id"]`, `["__typename"]`, 1) + `]}},
						{"type": "array", "items": {"anyOf": [` + botFriend + `,
							{"type": "object", "additionalProperties": false, "required": ["__typename"], "properties": {"__typename": {"const": "OwnedOnly"}, "handle": {"type": "string"}}},
							` + unknownOwnedFriend + `]}}]}}},
				{"type": "null"}]}}}`,
		accept: []string{
			`{"data": {"node": {"__typename": "Org"}}}`,
			`{"data": {"node": {"__typename": "Org", "pals": [{"__typename": "Team", "id": "1"}, {"__typename": "Guild"}]}}}`,
			`{"data": {"node": {"__typename": "Org", "pals": [{"__typename": "OwnedOnly", "handle": "o"}]}}}`,
		},
		reject: []string{
			// A new type resolves pals with one interface's declaration: Node's or OwnedMember's items, never both.
			`{"data": {"node": {"__typename": "Org", "pals": [{"__typename": "Team", "id": "1"}, {"__typename": "OwnedOnly", "handle": "o"}]}}}`,
			`{"data": {"node": {"__typename": "Org", "pals": [{}]}}}`,
		},
	}, {
		name: "other interfaces with the same selected shape share a branch",
		operation: `query Q {
			node(id: "1") {
				... on Named { pals { __typename @skip(if: true) } }
				... on Owned { pals { __typename @skip(if: true) } }
			}
		}`,
		data: `{"type": "object", "additionalProperties": false, "required": ["node"], "properties": {
			"node": {"anyOf": [
				{"type": "object", "additionalProperties": false, "required": ["pals"], "properties": {
					"pals": {"type": "array", "items": {"type": "object", "additionalProperties": false, "properties": {}}}}},
				{"type": "object", "additionalProperties": false, "properties": {
					"pals": {"type": "array", "items": {"type": "object", "additionalProperties": false, "properties": {}}}}},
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
					"__typename": {"type": "string", "not": {"enum": ["Bot", "User"]}}, "id": {"type": "string"}, "name": {"type": ["string", "null"]}}}]}}}`,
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
	}})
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

	inputs := inputSchemas{api: api, definitions: map[string]map[string]any{}}
	input := variablesSchema(inputs, operation)
	if len(inputs.definitions) != 0 {
		t.Errorf("definitions: %v", inputs.definitions)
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
						"url":       {"description": "An RFC 3986, RFC 3987, and RFC 6570 (level 4) compliant URI string.", "not": {"type": "null"}},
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
