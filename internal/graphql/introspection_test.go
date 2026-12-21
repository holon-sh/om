package graphql

import (
	"cmp"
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
	// A server of each edition, from the current one back to one before October 2021. The current one's schema is
	// larger than a tool's result may be, as a large API's is: GitHub's SDL is 1.6 MB.
	for i := 0; i <= len(editions); i++ {
		name, sdl := "current", readFile(t, "testdata/schema.graphql")
		if i == 0 {
			sdl += `"` + strings.Repeat("x", 1<<20) + `" scalar Large` + "\n"
		}
		served := sdl
		var lacks []string
		for _, e := range editions[:i] {
			name, lacks = "before "+e.name, append(lacks, e.lacks...)
			for _, lost := range e.loses {
				served = strings.ReplaceAll(served, lost, "")
			}
		}
		// The server deprecates @cost. buildSchema keeps no directive's deprecation, which no tool reads.
		sdl = strings.Replace(sdl, "@cost(value: Int!) on", `@cost(value: Int!) @deprecated(reason: "Costs are not counted.") on`, 1)
		t.Run(name, func(t *testing.T) {
			api := introspectionServer(t, sdlSchema(t, sdl), lacks...)
			upstream := core.NewUpstream(api.URL, nil, lookupToken, http.DefaultTransport)
			result, err := Introspect(t.Context(), upstream, bearer)
			if err != nil {
				t.Fatal(err)
			}
			got, err := buildSchema(result)
			if err != nil {
				t.Fatal(err)
			}
			want := sdlSchema(t, served)
			if i == len(editions) {
				want.Description = "" // An edition before October 2021 has no schema description.
			}
			assertSameSchema(t, got, want)
		})
	}
}

// A server that refuses introspection, here without a credential, fails Introspect with its own errors.
func TestIntrospectRefused(t *testing.T) {
	api := introspectionServer(t, sdlSchema(t, readFile(t, "testdata/schema.graphql")))
	_, err := Introspect(t.Context(), core.NewUpstream(api.URL, nil, lookupToken, http.DefaultTransport), nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401:\n- Bad credentials") {
		t.Fatalf("error: %v", err)
	}
}

// bearer sends OM_TOKEN, which lookupToken supplies, as the bearer token introspectionServer requires.
var bearer = core.Security{core.Bearer{Input: "OM_TOKEN"}}

func lookupToken(_ context.Context, name string) (string, bool) { return "secret", name == "OM_TOKEN" }

// introspectionServer is a GraphQL API that serves schema, whose introspection types lack the fields and arguments
// named by lacks (as schema coordinates). Like any GraphQL server it validates each query against its own schema, so it
// answers a query for a field it lacks with errors. It answers only introspection, and only with the bearer token "secret".
func introspectionServer(t *testing.T, schema *ast.Schema, lacks ...string) *httptest.Server {
	// The server has directive deprecation, which gqlparser's prelude, following September 2025, does not.
	directives := schema.Types["__Schema"].Fields.ForName("directives")
	directives.Arguments = append(directives.Arguments, &ast.ArgumentDefinition{Name: "includeDeprecated", Type: ast.NamedType("Boolean", nil)})
	for _, coordinate := range lacks {
		typ, member, _ := strings.Cut(coordinate, ".")
		name, argument, isArgument := strings.Cut(strings.TrimSuffix(member, ":)"), "(")
		definition := schema.Types[typ]
		if isArgument {
			field := definition.Fields.ForName(name)
			field.Arguments = slices.DeleteFunc(field.Arguments, func(a *ast.ArgumentDefinition) bool { return a.Name == argument })
		} else {
			definition.Fields = slices.DeleteFunc(definition.Fields, func(f *ast.FieldDefinition) bool { return f.Name == name })
		}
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
		encoder.Encode(map[string]any{"data": introspector{schema}.object(queryRoot{}, document.Operations[0].SelectionSet)})
	}))
	t.Cleanup(api.Close)
	return api
}

// introspector executes introspection queries against a schema, with the values
// https://spec.graphql.org/September2025/#sec-Schema-Introspection gives the fields that buildSchema reads.
type introspector struct{ schema *ast.Schema }

// queryRoot is the query root, which has only the introspection fields.
type queryRoot struct{}

func (x introspector) object(value any, set ast.SelectionSet) map[string]any {
	object := map[string]any{}
	for _, selection := range set {
		switch s := selection.(type) {
		case *ast.Field:
			include, _ := s.ArgumentMap(nil)["includeDeprecated"].(bool)
			object[s.Alias] = x.complete(x.fields(value, include)[s.Name], s.SelectionSet)
		case *ast.FragmentSpread:
			maps.Copy(object, x.object(value, s.Definition.SelectionSet))
		}
	}
	return object
}

func (x introspector) complete(value any, set ast.SelectionSet) any {
	switch v := value.(type) {
	case nil:
		return nil
	case []any:
		for i := range v {
			v[i] = x.complete(v[i], set)
		}
		return v
	}
	if len(set) == 0 {
		return value
	}
	return x.object(value, set)
}

func (x introspector) fields(value any, include bool) map[string]any {
	switch v := value.(type) {
	case queryRoot:
		return map[string]any{"__schema": x.schema}
	case *ast.Schema:
		ordered := slices.SortedFunc(maps.Values(v.Types), func(a, b *ast.Definition) int {
			return cmp.Or(cmp.Compare(a.Position.Src.Name, b.Position.Src.Name), cmp.Compare(a.Position.Start, b.Position.Start))
		})
		return map[string]any{
			"description":  orNull(v.Description),
			"types":        listOf(ordered, func(d *ast.Definition) any { return d }),
			"queryType":    x.named(v.Query.Name),
			"mutationType": nonNil(v.Mutation),
			"directives":   listed(slices.Collect(maps.Values(v.Directives)), include, func(d *ast.DirectiveDefinition) ast.DirectiveList { return d.Directives }),
		}
	case *ast.Type:
		switch {
		case v.NonNull:
			inner := *v
			inner.NonNull = false
			return map[string]any{"kind": "NON_NULL", "ofType": &inner}
		case v.Elem != nil:
			return map[string]any{"kind": "LIST", "ofType": v.Elem}
		}
		return x.fields(x.named(v.NamedType), include)
	case *ast.Definition:
		var specifiedBy any
		if d := v.Directives.ForName("specifiedBy"); d != nil {
			specifiedBy = d.Arguments.ForName("url").Value.Raw
		}
		// The query type's __schema and __type are not listed.
		fields := listed(slices.DeleteFunc(slices.Clone(v.Fields), func(f *ast.FieldDefinition) bool {
			return strings.HasPrefix(f.Name, "__")
		}), include, func(f *ast.FieldDefinition) ast.DirectiveList { return f.Directives })
		return map[string]any{
			"kind": string(v.Kind), "name": v.Name, "description": orNull(v.Description),
			"specifiedByURL": specifiedBy, "isOneOf": v.Directives.ForName("oneOf") != nil,
			"fields": fields, "inputFields": fields,
			"interfaces":    listOf(v.Interfaces, x.named),
			"possibleTypes": listOf(v.Types, x.named),
			"enumValues":    listed(v.EnumValues, include, func(e *ast.EnumValueDefinition) ast.DirectiveList { return e.Directives }),
		}
	case *ast.FieldDefinition: // a __Field, or an input object's __InputValue
		return memberFields(v.Name, v.Description, v.Directives, map[string]any{
			"args": listed(v.Arguments, include, func(a *ast.ArgumentDefinition) ast.DirectiveList { return a.Directives }),
			"type": v.Type, "defaultValue": defaultLiteral(v.DefaultValue),
		})
	case *ast.ArgumentDefinition:
		return memberFields(v.Name, v.Description, v.Directives, map[string]any{"type": v.Type, "defaultValue": defaultLiteral(v.DefaultValue)})
	case *ast.EnumValueDefinition:
		return memberFields(v.Name, v.Description, v.Directives, nil)
	case *ast.DirectiveDefinition:
		return map[string]any{
			"name": v.Name, "description": orNull(v.Description), "isRepeatable": v.IsRepeatable, "locations": v.Locations,
			"args": listed(v.Arguments, include, func(a *ast.ArgumentDefinition) ast.DirectiveList { return a.Directives }),
		}
	}
	return nil
}

func (x introspector) named(name string) any { return nonNil(x.schema.Types[name]) }

func nonNil[T any](p *T) any {
	if p == nil {
		return nil
	}
	return p
}

func defaultLiteral(value *ast.Value) any {
	if value == nil {
		return nil
	}
	return value.String()
}

func memberFields(name, description string, directives ast.DirectiveList, extra map[string]any) map[string]any {
	out := map[string]any{"name": name, "description": orNull(description), "isDeprecated": false}
	if d := directives.ForName("deprecated"); d != nil {
		out["isDeprecated"], out["deprecationReason"] = true, d.Arguments.ForName("reason").Value.Raw
	}
	maps.Copy(out, extra)
	return out
}

// listed returns items without deprecated ones unless include is true: introspection lists those only when asked to.
func listed[T any](items []T, include bool, directives func(T) ast.DirectiveList) []any {
	values := []any{}
	for _, item := range items {
		if include || directives(item).ForName("deprecated") == nil {
			values = append(values, item)
		}
	}
	return values
}

func listOf[T any](items []T, f func(T) any) []any {
	values := make([]any, len(items))
	for i, item := range items {
		values[i] = f(item)
	}
	return values
}

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}
