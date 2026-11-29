package graphql

import (
	"os"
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

// TestDescribedOperation compiles the operation the design note shows, whose descriptions only gqlparser v2.5.64 and
// later can read, so a downgrade fails here.
func TestDescribedOperation(t *testing.T) {
	kept, omitted, err := operations(github(t), map[string][]byte{"viewer.graphql": []byte(`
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
`)})
	if err != nil || len(kept) != 1 || len(omitted) != 0 {
		t.Fatalf("a described operation did not compile: %v, %+v", err, omitted)
	}
	viewer := kept[0]
	if want := "The signed-in user's login and their most recently pushed repositories.\n\n" + partialResult; viewer.description != want {
		t.Fatalf("description: %q", viewer.description)
	}
	if variable := viewer.definition.VariableDefinitions.ForName("count"); variable == nil || variable.Description != "How many repositories, at most 100." {
		t.Fatalf("the variable's description did not reach the operation: %+v", variable)
	}
	const sent = `query Viewer ($count: Int = 10) {
	viewer {
		login
		repositories(first: $count, orderBy: {field:PUSHED_AT,direction:DESC}) {
			nodes {
				name
				url
				isPrivate
			}
		}
	}
}
`
	if viewer.document != sent {
		t.Fatalf("the document om sends is not the operation without its descriptions:\n%s", viewer.document)
	}
}

func TestOperations(t *testing.T) {
	files := map[string][]byte{
		"repository.graphql": []byte(`
query Repository($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    ...RepositoryFields
    issues(first: 5, states: [OPEN]) { nodes { ...IssueFields } }
  }
}
fragment RepositoryFields on Repository { name url stargazerCount }
`),
		"fragments.graphql": []byte(`
"Shared across files by name."
fragment IssueFields on Issue { title number author { login ... on User { name } } }
fragment Unused on User { login }
fragment Lazy on User { ... @defer { login } }
`),
		"star.graphql": []byte(`mutation Star($id: ID!) { addStar(input: {starrableId: $id}) { starrable { stargazerCount } } }`),
		"omitted.graphql": []byte(`
query { viewer { login } }
subscription Stars { viewer { login } }
query Deferred { viewer { ... @defer { login } } }
query SpreadsDeferred { viewer { ...Lazy } }
query Streamed { viewer { repositories(first: 2) { nodes @stream { name } } } }
query Tagged($login: String @deprecated) { viewer { login } }
query Invalid { viewer { nmae } }
`),
	}
	kept, omitted, err := operations(github(t), files)
	if err != nil {
		t.Fatal(err)
	}
	wantOmitted := []string{
		"omitted.graphql: anonymous query: an operation needs a name to be a tool",
		"subscription Stars: a subscription answers with a stream, which a tool call cannot return",
		"query Deferred: @defer delivers its result incrementally, which a tool call cannot return",
		"query SpreadsDeferred: @defer delivers its result incrementally, which a tool call cannot return",
		"query Streamed: @stream delivers its result incrementally, which a tool call cannot return",
		"query Tagged: om cannot yet send a directive on a variable definition (vektah/gqlparser#540)",
		`query Invalid: Cannot query field "nmae" on type "User". Did you mean "name"?`,
	}
	if len(omitted) != len(wantOmitted) {
		t.Fatalf("omitted: %+v", omitted)
	}
	for i, want := range wantOmitted {
		if omitted[i].String() != want {
			t.Fatalf("omission %d: %s, want %s", i, omitted[i], want)
		}
	}
	if len(kept) != 2 || kept[0].definition.Name != "Repository" || kept[1].definition.Name != "Star" {
		t.Fatalf("kept, in file name order: %+v", kept)
	}
	repository, star := kept[0], kept[1]
	const sent = `query Repository ($owner: String!, $name: String!) {
	repository(owner: $owner, name: $name) {
		... RepositoryFields
		issues(first: 5, states: [OPEN]) {
			nodes {
				... IssueFields
			}
		}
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
}
`
	if repository.document != sent {
		t.Fatalf("the document of an operation is not it and the fragments it spreads, by name:\n%s", repository.document)
	}
	if want := "Query.repository: Lookup a given repository by the owner and repository name.\n\n" + partialResult; repository.description != want {
		t.Fatalf("root field description: %q", repository.description)
	}
	if want := "Mutation.addStar: Adds a star to a Starrable.\n\n" + partialResult; star.description != want {
		t.Fatalf("root field description of a mutation: %q", star.description)
	}
}

// TestOperationsShareNoNodes compiles two operations that spread one fragment, whose argument is each operation's
// own variable: each operation's fragment must resolve that variable to its own definition.
func TestOperationsShareNoNodes(t *testing.T) {
	kept, omitted, err := operations(github(t), map[string][]byte{"repositories.graphql": []byte(`
query Few($first: Int = 3) { viewer { ...Repositories } }
query Many($first: Int!) { viewer { ...Repositories } }
fragment Repositories on User { repositories(first: $first) { totalCount } }
`)})
	if err != nil || len(kept) != 2 || len(omitted) != 0 {
		t.Fatalf("%v, %+v", err, omitted)
	}
	for _, o := range kept {
		fragment := o.definition.SelectionSet[0].(*ast.Field).SelectionSet[0].(*ast.FragmentSpread).Definition
		argument := fragment.SelectionSet[0].(*ast.Field).Arguments.ForName("first")
		if argument.Value.VariableDefinition != o.definition.VariableDefinitions.ForName("first") {
			t.Fatalf("%s's fragment reads another operation's $first", o.definition.Name)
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
"Printed from an introspection result, as many tools print it."
scalar String
scalar Boolean
type Query { greeting(loud: Boolean): String }
`))
	if err != nil {
		t.Fatalf("SDL that declares built-in scalars did not load: %v", err)
	}
	kept, _, err := operations(schema, map[string][]byte{"q.graphql": []byte("query Greeting { greeting(loud: true) }")})
	if err != nil || len(kept) != 1 {
		t.Fatalf("an operation on the built-in scalars did not compile: %v", err)
	}
	if schema.Types["__Type"] == nil || schema.Directives["oneOf"] == nil || schema.Directives["specifiedBy"] == nil {
		t.Fatal("the schema lacks the specification's introspection types or directives")
	}
	if _, err := loadSchema([]byte("type Query { a: Nope }")); err == nil {
		t.Fatal("loaded a schema that names an undefined type")
	}
	if _, err := validSchema(validator.PreludeDocument()); err != nil {
		t.Fatalf("a schema document that repeats every built-in type, as an introspection result does, did not load: %v", err)
	}
}
