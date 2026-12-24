package graphql

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/om/internal/core"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// Each edition of the specification, or proposal a server may follow, that added introspection fields, newest first,
// and the SDL that a schema read from a server before it loses.
var editions = []struct {
	name string
	// lacks is what a server before this edition does not have.
	lacks []string
	// loses is the text of schema.graphql that such a server cannot report.
	loses []string
}{
	// graphql-js 17's experimental directive deprecation: __Schema.directives lists a deprecated directive only when
	// asked to include it.
	{"directive deprecation", []string{"__Schema.directives(includeDeprecated:)"}, []string{
		"directive @cost(value: Int!) on FIELD_DEFINITION\n",
	}},
	{"September 2025", []string{
		"__Type.isOneOf", "__InputValue.isDeprecated", "__InputValue.deprecationReason",
		"__Type.inputFields(includeDeprecated:)", "__Field.args(includeDeprecated:)", "__Directive.args(includeDeprecated:)",
	}, []string{
		" @oneOf",
		// Without includeDeprecated, a server lists no deprecated argument or input field.
		"    after: String @deprecated(reason: \"Pages are numbered now.\")\n",
		"  legacy: Boolean @deprecated(reason: \"Ignored.\")\n",
	}},
	{"October 2021", []string{"__Schema.description", "__Type.specifiedByURL", "__Directive.isRepeatable"}, []string{
		` @specifiedBy(url: "https://scalars.graphql.org/andimarek/date-time")`,
		" repeatable",
	}},
}

func TestIntrospect(t *testing.T) {
	// A server of each edition, from the current one back to one before October 2021.
	for i := 0; i <= len(editions); i++ {
		name, sdl := "current", readFile(t, "testdata/schema.graphql")
		if i == 0 {
			sdl += `"` + large + `" scalar Large` + "\n"
		}
		var lacks []string
		for _, e := range editions[:i] {
			name, lacks = "before "+e.name, append(lacks, e.lacks...)
			for _, lost := range e.loses {
				sdl = strings.ReplaceAll(sdl, lost, "")
			}
		}
		t.Run(name, func(t *testing.T) {
			api := introspectionServer(t, lacks...)
			upstream := core.NewUpstream(api.URL, nil, lookupToken, http.DefaultTransport)
			result, err := Introspect(t.Context(), upstream, bearer)
			if err != nil {
				t.Fatal(err)
			}
			// buildSchema drops deprecation, but the result, which a host may keep, reports it.
			members := len(deprecated.FindAllString(sdl, -1))
			for _, report := range []string{`"isDeprecated":true`, `"deprecationReason":"`} {
				if n := strings.Count(string(result), report); n != members {
					t.Fatalf("the introspection result has %s %d times, want %d", report, n, members)
				}
			}
			got, err := buildSchema(result)
			if err != nil {
				t.Fatal(err)
			}
			want := sdlSchema(t, sdl)
			if i == len(editions) {
				want.Description = "" // An edition before October 2021 has no schema description.
			}
			assertSameSchema(t, got, want)
		})
	}
}

// A server that refuses introspection, here without a credential, fails Introspect with its own errors.
func TestIntrospectRefused(t *testing.T) {
	api := introspectionServer(t)
	_, err := Introspect(t.Context(), core.NewUpstream(api.URL, nil, lookupToken, http.DefaultTransport), nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401:\n- Bad credentials") {
		t.Fatalf("error: %v", err)
	}
}

// large is a description that makes the current edition's schema larger than a tool's result may be, as a large API's
// is: GitHub's SDL is 1.6 MB.
var large = strings.Repeat("x", 1<<20)

// bearer sends OM_TOKEN, which lookupToken supplies, as the bearer token introspectionServer requires.
var bearer = core.Security{core.Bearer{Input: "OM_TOKEN"}}

func lookupToken(_ context.Context, name string) (string, bool) { return "secret", name == "OM_TOKEN" }

// introspectionServer is a GraphQL API that serves testdata/schema.graphql, and a Large scalar when it lacks nothing.
// Its introspection types lack the fields and arguments named by lacks (as schema coordinates). Like any GraphQL server
// it validates each query against its own schema, so it answers a query for a field it lacks with errors. It answers
// only introspection, as graphql-js does, and only with the bearer token "secret".
func introspectionServer(t *testing.T, lacks ...string) *httptest.Server {
	var full struct{ Data map[string]any }
	if err := json.Unmarshal([]byte(readFile(t, "testdata/schema.graphql-js.json")), &full); err != nil {
		t.Fatal(err)
	}
	served := full.Data["__schema"].(map[string]any)
	// The server deprecates @cost, so it lists it only when asked to.
	member(served, "directives", "cost")["isDeprecated"] = true
	if len(lacks) == 0 {
		served["types"] = append(served["types"].([]any), map[string]any{"kind": "SCALAR", "name": "Large", "description": large})
	}
	schema := sdlSchema(t, readFile(t, "testdata/schema.graphql"))
	// The server has directive deprecation, which gqlparser's prelude, following September 2025, does not.
	directives := schema.Types["__Schema"].Fields.ForName("directives")
	directives.Arguments = append(directives.Arguments, &ast.ArgumentDefinition{Name: "includeDeprecated", Type: ast.NamedType("Boolean", nil)})
	for _, coordinate := range lacks {
		typ, field, _ := strings.Cut(coordinate, ".")
		name, argument, isArgument := strings.Cut(strings.TrimSuffix(field, ":)"), "(")
		definition, owner, key := schema.Types[typ], member(served, "types", typ), "fields"
		if isArgument {
			field := definition.Fields.ForName(name)
			field.Arguments = slices.DeleteFunc(field.Arguments, func(a *ast.ArgumentDefinition) bool { return a.Name == argument })
			owner, key, name = member(owner, "fields", name), "args", argument
		} else {
			definition.Fields = slices.DeleteFunc(definition.Fields, func(f *ast.FieldDefinition) bool { return f.Name == name })
		}
		owner[key] = slices.DeleteFunc(owner[key].([]any), func(m any) bool { return m.(map[string]any)["name"] == name })
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			encoder.Encode(map[string]any{"errors": []map[string]any{{"message": "Bad credentials"}}})
			return
		}
		var body struct{ Query string }
		json.NewDecoder(r.Body).Decode(&body)
		document, errs := gqlparser.LoadQueryWithRules(schema, body.Query, nil)
		if len(errs) != 0 {
			encoder.Encode(map[string]any{"errors": errs})
			return
		}
		encoder.Encode(map[string]any{"data": selected(full.Data, document.Operations[0].SelectionSet, false)})
	}))
	t.Cleanup(api.Close)
	return api
}

// member is the object named name in the list that object holds under key.
func member(object map[string]any, key, name string) map[string]any {
	list := object[key].([]any)
	return list[slices.IndexFunc(list, func(m any) bool { return m.(map[string]any)["name"] == name })].(map[string]any)
}

// selected is what set selects of value, a part of an introspection answer. A list holds what is deprecated only when
// include is true: introspection lists that only when asked to.
// https://spec.graphql.org/September2025/#sec-Schema-Introspection
func selected(value any, set ast.SelectionSet, include bool) any {
	switch v := value.(type) {
	case []any:
		items := []any{}
		for _, item := range v {
			if object, _ := item.(map[string]any); include || object["isDeprecated"] != true {
				items = append(items, selected(item, set, include))
			}
		}
		return items
	case map[string]any:
		object := map[string]any{}
		for _, selection := range set {
			switch s := selection.(type) {
			case *ast.Field:
				object[s.Alias] = selected(v[s.Name], s.SelectionSet, s.ArgumentMap(nil)["includeDeprecated"] == true)
			case *ast.FragmentSpread:
				maps.Copy(object, selected(v, s.Definition.SelectionSet, include).(map[string]any))
			}
		}
		return object
	}
	return value
}
