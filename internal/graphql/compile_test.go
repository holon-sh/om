package graphql

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/validator"
)

// github is the trimmed copy of GitHub's published schema in testdata.
func github(t *testing.T) *ast.Schema {
	t.Helper()
	sdl, err := os.ReadFile("testdata/github.graphql")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := loadSchema(sdl)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// TestOperations compiles operations files over GitHub's schema. Viewer is the design note's operation: its
// descriptions only gqlparser v2.5.64 and later can read, so a downgrade fails here. Few and Many spread one fragment
// whose argument is each one's own variable.
func TestOperations(t *testing.T) {
	files := map[string][]byte{
		"repository.graphql": []byte(`
query Repository($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    ...RepositoryFields
  }
}
fragment RepositoryFields on Repository {
  name url stargazerCount
  issues(first: 5, states: [OPEN]) { nodes { ...IssueFields } }
}
`),
		"fragments.graphql": []byte(`
"Shared across files by name."
fragment IssueFields on Issue { title number author { login ... on User { name } } }
fragment Unused on User { login }
fragment Lazy on User { ... @defer { login } }
`),
		"repositories.graphql": []byte(`
"Few\frepositories." query Few($first: Int = 3) { viewer { ...Repositories } }
query Many($first: Int!) { viewer { ...Repositories } }
fragment Repositories on User { repositories(first: $first) { totalCount } }
`),
		"star.graphql": []byte(`
mutation Star($id: ID!) { __typename ...StarFields ...StarFields }
fragment StarFields on Mutation { addStar(input: {starrableId: $id}) { starrable { stargazerCount } } }
`),
		"viewer.graphql": []byte(`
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
}
`),
		"omitted.graphql": []byte(`
query { viewer { login } }
subscription Stars { viewer { login } }
query Deferred { viewer { ... @defer { login } } }
query SpreadsDeferred { viewer { ...Lazy } }
query Streamed { viewer { repositories(first: 2) { nodes @stream { name } } } }
query Tagged($login: String @deprecated) { viewer { login } }
query Invalid { viewer { nmae } }
query Huge { viewer { repositories(first: 3000000000) { totalCount } } }
`),
	}
	kept, omitted, err := operations(github(t), files)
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
		"omitted.graphql: anonymous query: an operation needs a name to be a tool",
		"subscription Stars: a subscription answers with a stream, which a tool call cannot return",
		"query Deferred: @defer delivers its result incrementally, which a tool call cannot return",
		"query SpreadsDeferred: @defer delivers its result incrementally, which a tool call cannot return",
		"query Streamed: @stream delivers its result incrementally, which a tool call cannot return",
		"query Tagged: om cannot yet send a directive on a variable definition (vektah/gqlparser#540)",
		`query Invalid: Cannot query field "nmae" on type "User". Did you mean "name"?`,
		"query Huge: Int cannot represent non 32-bit signed integer value: 3000000000",
	}; !slices.Equal(reasons, want) {
		t.Fatalf("omitted:\n%s", strings.Join(reasons, "\n"))
	}
	if want := []string{"Few", "Many", "Repository", "Star", "Viewer"}; !slices.Equal(names, want) {
		t.Fatalf("kept, in file name order and then source order: %v", names)
	}
	few, many, repository, star, viewer := kept[0], kept[1], kept[2], kept[3], kept[4]
	const sent = `query Repository ($owner: String!, $name: String!) {
	repository(owner: $owner, name: $name) {
		... RepositoryFields
	}
}
fragment IssueFields on Issue {
	title
	number
	author {
		login
		... on User {
			name
		}
	}
}
fragment RepositoryFields on Repository {
	name
	url
	stargazerCount
	issues(first: 5, states: [OPEN]) {
		nodes {
			... IssueFields
		}
	}
}
`
	if repository.document != sent {
		t.Fatalf("the document of an operation is not it and the fragments it spreads, by name, without descriptions:\n%s", repository.document)
	}
	const caveat = "\n\nA result may be partial: errors then lists each path where data is null, and why."
	for o, want := range map[operation]string{
		repository: "Query.repository: Lookup a given repository by the owner and repository name.",
		star:       "Mutation.addStar: Adds a star to a Starrable.",
		viewer:     "The signed-in user's login and their most recently pushed repositories.",
		few:        "Few\frepositories.",
	} {
		if description := describe(o.definition); description != want+caveat {
			t.Fatalf("%s's description: %q", o.definition.Name, description)
		}
	}
	if variable := viewer.definition.VariableDefinitions.ForName("count"); variable.Description != "How many repositories, at most 100." {
		t.Fatalf("a variable's description is not on the operation: %q", variable.Description)
	}
	for _, o := range []operation{few, many} {
		fragment := o.definition.SelectionSet[0].(*ast.Field).SelectionSet[0].(*ast.FragmentSpread).Definition
		argument := fragment.SelectionSet[0].(*ast.Field).Arguments.ForName("first")
		if argument.Value.VariableDefinition != o.definition.VariableDefinitions.ForName("first") {
			t.Fatalf("%s's fragment reads another operation's $first: the operations share a node", o.definition.Name)
		}
	}
}

func TestOperationsRefuseTheDocuments(t *testing.T) {
	schema := github(t)
	for name, files := range map[string]map[string][]byte{
		"a type system definition": {"schema.graphql": []byte("type Query { a: String }")},
		"a fragment defined twice": {
			"a.graphql": []byte("fragment Login on User { login }"),
			"b.graphql": []byte("fragment Login on User { name }"),
		},
		"fragment variables": {"q.graphql": []byte("query Q { viewer { ...Login } } fragment Login($y: Int @skip(if: true)) on User { login }")},
	} {
		if _, _, err := operations(schema, files); err == nil {
			t.Fatalf("%s compiled", name)
		}
	}
	_, _, err := operations(schema, map[string][]byte{"broken.graphql": []byte("query Q {\n  viewer {\n    login\n  }\n")})
	if err == nil || !strings.HasPrefix(err.Error(), "broken.graphql:5:1: ") {
		t.Fatalf("a parse error does not name the file, line and column: %v", err)
	}
}

func TestLoadSchema(t *testing.T) {
	schema, err := loadSchema([]byte(`
"Printed from an introspection result by an older server, as many tools print it."
scalar String
scalar Boolean
directive @deprecated(reason: String = "No longer supported") on FIELD_DEFINITION | ENUM_VALUE
type Query { greeting(loud: Boolean @deprecated(reason: "Always loud."), name: String): String }
`))
	if err != nil {
		t.Fatalf("SDL that declares built-in scalars and directives did not load: %v", err)
	}
	kept, _, err := operations(schema, map[string][]byte{"q.graphql": []byte("query Greeting { greeting(loud: true) }")})
	if err != nil || len(kept) != 1 {
		t.Fatalf("an operation on the built-in scalars did not compile: %v", err)
	}
	if _, err := loadSchema([]byte("type Query { a: Nope }")); err == nil {
		t.Fatal("loaded a schema that names an undefined type")
	}
	if _, err := validSchema(validator.PreludeDocument()); err != nil {
		t.Fatalf("a schema document that repeats every built-in type, as an introspection result does, did not load: %v", err)
	}
}
