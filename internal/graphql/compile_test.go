package graphql

import (
	"slices"
	"strings"
	"testing"
)

// TestOperations compiles operations files over objectSDL. Few and Many spread one fragment whose argument is each
// one's own variable.
func TestOperations(t *testing.T) {
	files := map[string][]byte{
		"find.graphql": []byte(`
query Find("Whom to find." $id: ID!) {
  user(id: $id) {
    ...UserFields
  }
}
fragment UserFields on User {
  name friends(first: 5) { ...FriendFields }
}
`),
		"fragments.graphql": []byte(`
"Shared across files by name."
fragment FriendFields on User { id ... on User { role } }
fragment Unused on User { id }
fragment Lazy on User { ... @defer { id } }
`),
		"friends.graphql": []byte(`
"Few\ffriends." query Few($first: Int = 3) { viewer { ...Friends } }
query Many($first: Int!) { viewer { ...Friends } }
fragment Friends on User { friends(first: $first) { id } }
`),
		"rename.graphql": []byte(`
mutation Rename($name: String!) { __typename ...Renamed ...Renamed }
fragment Renamed on Mutation { rename(name: $name) { id } }
`),
		"omitted.graphql": []byte(`
query { viewer { id } }
query Deferred { viewer { ... @defer { id } } }
query SpreadsDeferred { viewer { ...Lazy } }
query Streamed { viewer { friends(first: 2) @stream { id } } }
query Tagged($id: String @deprecated) { viewer { id } }
query Invalid { viewer { nmae } }
query Huge { viewer { friends(first: 3000000000) { id } } }
`),
	}
	kept, omitted, err := operations(load(t, objectSDL), files)
	if err != nil {
		t.Fatal(err)
	}
	var reasons, names []string
	for _, omission := range omitted {
		reasons = append(reasons, omission.String())
	}
	for _, o := range kept {
		names = append(names, o.definition.Name)
	}
	if want := []string{
		"omitted.graphql: anonymous query: an operation needs a name to be a tool or an event type",
		"query Deferred: @defer delivers a result incrementally, in parts om does not assemble",
		"query SpreadsDeferred: @defer delivers a result incrementally, in parts om does not assemble",
		"query Streamed: @stream delivers a result incrementally, in parts om does not assemble",
		"query Tagged: om cannot yet send a directive on a variable definition (vektah/gqlparser#540)",
		`query Invalid: Cannot query field "nmae" on type "User". Did you mean "name"?`,
		"query Huge: Int cannot represent non 32-bit signed integer value: 3000000000",
	}; !slices.Equal(reasons, want) {
		t.Fatalf("omitted:\n%s", strings.Join(reasons, "\n"))
	}
	if want := []string{"Find", "Few", "Many", "Rename"}; !slices.Equal(names, want) {
		t.Fatalf("kept, in file name order and then source order: %v", names)
	}
	find, few, rename := kept[0], kept[1], kept[3]
	const sent = `query Find ($id: ID!) {
	user(id: $id) {
		... UserFields
	}
}
fragment FriendFields on User {
	id
	... on User {
		role
	}
}
fragment UserFields on User {
	name
	friends(first: 5) {
		... FriendFields
	}
}
`
	if find.document != sent {
		t.Fatalf("the document of an operation is not it and the fragments it spreads, by name, without descriptions:\n%s", find.document)
	}
	const caveat = "\n\nA result may be partial: errors then lists each path where data is null, and why."
	for o, want := range map[operation]string{
		find:   "Query.user: Looks up a user.",
		rename: "Mutation.rename: Renames the viewer.",
		few:    "Few\ffriends.",
	} {
		if description := describe(o.definition); description != want+caveat {
			t.Fatalf("%s's description: %q", o.definition.Name, description)
		}
	}
}

func TestOperationsRefuseTheDocuments(t *testing.T) {
	schema := load(t, objectSDL)
	for name, files := range map[string]map[string][]byte{
		"a type system definition": {"schema.graphql": []byte("type Query { a: String }")},
		"a fragment defined twice": {
			"a.graphql": []byte("fragment Same on User { id }"),
			"b.graphql": []byte("fragment Same on User { name }"),
		},
		"fragment variables": {"q.graphql": []byte("query Q { viewer { ...Same } } fragment Same($y: Int @skip(if: true)) on User { id }")},
	} {
		if _, _, err := operations(schema, files); err == nil {
			t.Fatalf("%s compiled", name)
		}
	}
	_, _, err := operations(schema, map[string][]byte{"broken.graphql": []byte("query Q {\n  viewer {\n    id\n  }\n")})
	if err == nil || !strings.HasPrefix(err.Error(), "broken.graphql:5:1: ") {
		t.Fatalf("a parse error does not name the file, line and column: %v", err)
	}
}

func TestLoadSchema(t *testing.T) {
	load(t, `
"Printed from an introspection result by an older server, as many tools print it."
scalar String
scalar Boolean
directive @deprecated(reason: String = "No longer supported") on FIELD_DEFINITION | ENUM_VALUE
type Query { greeting(loud: Boolean @deprecated(reason: "Always loud."), name: String): String }
`)
	if _, err := loadSchema([]byte("type Query { a: Nope }")); err == nil {
		t.Fatal("loaded a schema that names an undefined type")
	}
}
