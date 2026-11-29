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
			object[s.Alias] = x.complete(x.field(value, s.Name, s.ArgumentMap(nil)), s.SelectionSet)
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

func (x introspector) field(value any, name string, arguments map[string]any) any {
	include, _ := arguments["includeDeprecated"].(bool)
	switch v := value.(type) {
	case queryRoot:
		switch name {
		case "__schema":
			return x.schema
		case "__type":
			return x.named(arguments["name"].(string))
		}
	case *ast.Schema:
		switch name {
		case "description":
			return orNull(v.Description)
		case "types":
			return inSourceOrder(v.Types)
		case "queryType":
			return x.named(v.Query.Name)
		case "mutationType":
			if v.Mutation != nil {
				return v.Mutation
			}
		case "directives":
			return listed(slices.Collect(maps.Values(v.Directives)), include)
		}
	case *ast.Type:
		switch {
		case v.NonNull:
			inner := *v
			inner.NonNull = false
			return map[string]any{"kind": "NON_NULL", "name": nil, "ofType": &inner}[name]
		case v.Elem != nil:
			return map[string]any{"kind": "LIST", "name": nil, "ofType": v.Elem}[name]
		}
		return x.field(x.named(v.NamedType), name, arguments)
	case *ast.Definition:
		return x.typeField(v, name, include)
	case *ast.FieldDefinition: // a __Field, or an input object's __InputValue
		switch name {
		case "name":
			return v.Name
		case "description":
			return orNull(v.Description)
		case "args":
			return listed(v.Arguments, include)
		case "type":
			return v.Type
		case "defaultValue":
			return defaultLiteral(v.DefaultValue)
		}
		return deprecation(v.Directives, name)
	case *ast.ArgumentDefinition:
		switch name {
		case "name":
			return v.Name
		case "description":
			return orNull(v.Description)
		case "type":
			return v.Type
		case "defaultValue":
			return defaultLiteral(v.DefaultValue)
		}
		return deprecation(v.Directives, name)
	case *ast.EnumValueDefinition:
		switch name {
		case "name":
			return v.Name
		case "description":
			return orNull(v.Description)
		}
		return deprecation(v.Directives, name)
	case *ast.DirectiveDefinition:
		switch name {
		case "name":
			return v.Name
		case "description":
			return orNull(v.Description)
		case "isRepeatable":
			return v.IsRepeatable
		case "locations":
			return v.Locations
		case "args":
			return listed(v.Arguments, include)
		}
	}
	return nil
}

// typeField is a __Type's field. A server answers null for a list that does not apply to the type's kind; buildSchema
// reads only the lists that apply, so this serves every kind's.
func (x introspector) typeField(v *ast.Definition, name string, include bool) any {
	switch name {
	case "kind":
		return string(v.Kind)
	case "name":
		return v.Name
	case "description":
		return orNull(v.Description)
	case "specifiedByURL":
		if d := v.Directives.ForName("specifiedBy"); d != nil {
			return d.Arguments.ForName("url").Value.Raw
		}
	case "isOneOf":
		return v.Directives.ForName("oneOf") != nil
	case "fields", "inputFields":
		// The query type's __schema and __type are not listed.
		return listed(slices.DeleteFunc(slices.Clone(v.Fields), func(f *ast.FieldDefinition) bool {
			return strings.HasPrefix(f.Name, "__")
		}), include)
	case "interfaces":
		return listOf(v.Interfaces, x.named)
	case "possibleTypes":
		return listOf(v.Types, x.named)
	case "enumValues":
		return listed(v.EnumValues, include)
	}
	return nil
}

// named is the definition of the type called name, or nil: never a nil *ast.Definition, which is not a null.
func (x introspector) named(name string) any {
	if d := x.schema.Types[name]; d != nil {
		return d
	}
	return nil
}

func defaultLiteral(value *ast.Value) any {
	if value == nil {
		return nil
	}
	return value.String()
}

// deprecation is isDeprecated or deprecationReason. Every @deprecated in the tests' schemas gives its reason.
func deprecation(directives ast.DirectiveList, name string) any {
	d := directives.ForName("deprecated")
	switch {
	case name == "isDeprecated":
		return d != nil
	case d != nil:
		return d.Arguments.ForName("reason").Value.Raw
	}
	return nil
}

// listed is the fields, enum values, arguments or directives of something, without the deprecated ones unless include:
// introspection lists those only when asked to.
func listed[T interface {
	*ast.FieldDefinition | *ast.EnumValueDefinition | *ast.ArgumentDefinition | *ast.DirectiveDefinition
}](items []T, include bool) []any {
	values := []any{}
	for _, item := range items {
		var directives ast.DirectiveList
		switch i := any(item).(type) {
		case *ast.FieldDefinition:
			directives = i.Directives
		case *ast.EnumValueDefinition:
			directives = i.Directives
		case *ast.ArgumentDefinition:
			directives = i.Directives
		case *ast.DirectiveDefinition:
			directives = i.Directives
		}
		if include || directives.ForName("deprecated") == nil {
			values = append(values, item)
		}
	}
	return values
}

// inSourceOrder is a schema's types in the order of their source text, as a server lists them in the order it built
// them.
func inSourceOrder(types map[string]*ast.Definition) []any {
	return listOf(slices.SortedFunc(maps.Values(types), func(a, b *ast.Definition) int {
		return cmp.Or(cmp.Compare(a.Position.Src.Name, b.Position.Src.Name), cmp.Compare(a.Position.Start, b.Position.Start))
	}), itself)
}

func listOf[T any](items []T, f func(T) any) []any {
	values := make([]any, len(items))
	for i, item := range items {
		values[i] = f(item)
	}
	return values
}

func itself[T any](item T) any { return item }

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}
