package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/holon-sh/om/internal/core"
)

// Introspect reads the schema the API at upstream serves, as the JSON of an introspection result that Draft reads.
// It is the one place this package drives an exchange, and it does so through core's Upstream, so the credentials and
// the egress a host imposes apply as they do to every tool call. It reads within a document's size limit, not a tool
// result's: GitHub's and Linear's SDL are each about 1.6 MB, past the 1 MiB a tool's result may hold.
//
// It asks twice, and never guesses. Servers that predate an edition reject the introspection fields it added, so
// Introspect first asks which fields, and which arguments of those fields, the introspection types have, and then asks
// for the whole schema with every field that server has: the schema's description, specifiedByURL and isRepeatable
// (October 2021), isOneOf and deprecated arguments and input fields (September 2025), and deprecated directives, which
// graphql-js 17 lists only when asked, as its experimental directive deprecation. Both requests are Operations
// sent like any tool's, and their responses are read as a tool's are: a request error or null data fails Introspect
// with the API's errors.
// https://spec.graphql.org/September2025/#sec-Schema-Introspection
func Introspect(ctx context.Context, upstream core.Upstream, security core.Security) ([]byte, error) {
	upstream = upstream.ForDocument()
	data, err := introspect(ctx, upstream, security, "IntrospectionFields", introspectionFields)
	if err != nil {
		return nil, err
	}
	var fields struct {
		Schema introspectionSchema `json:"__schema"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("GraphQL introspection: %w", err)
	}
	supported := map[coordinate]bool{}
	for _, typ := range fields.Schema.Types {
		for _, f := range typ.Fields {
			supported[coordinate{typ.Name, f.Name, ""}] = true
			for _, a := range f.Args {
				supported[coordinate{typ.Name, f.Name, a.Name}] = true
			}
		}
	}
	return introspect(ctx, upstream, security, "IntrospectionQuery", introspectionQuery(supported))
}

// introspectionFields asks for the fields, and their arguments, of every type, the introspection types among them.
const introspectionFields = `query IntrospectionFields { __schema { types { name fields { name args { name } } } } }`

// introspectionQuery is graphql-js's getIntrospectionQuery, with each field and argument that is not in every edition
// asked for only when supported holds its schema coordinate. A type reference reads nine levels of ofType, as
// graphql-js does: enough for four nested lists of a non-null type, each list non-null.
func introspectionQuery(supported map[coordinate]bool) string {
	field := func(typ, name string) string {
		if supported[coordinate{typ, name, ""}] {
			return name
		}
		return ""
	}
	includeDeprecated := func(typ, field string) string {
		if supported[coordinate{typ, field, "includeDeprecated"}] {
			return "(includeDeprecated: true)"
		}
		return ""
	}
	return `query IntrospectionQuery {
  __schema {
    ` + field("__Schema", "description") + `
    queryType { name }
    mutationType { name }
    subscriptionType { name }
    types { ...FullType }
    directives` + includeDeprecated("__Schema", "directives") + ` {
      name
      description
      ` + field("__Directive", "isRepeatable") + `
      locations
      args` + includeDeprecated("__Directive", "args") + ` { ...InputValue }
    }
  }
}
fragment FullType on __Type {
  kind
  name
  description
  ` + field("__Type", "specifiedByURL") + `
  ` + field("__Type", "isOneOf") + `
  fields(includeDeprecated: true) {
    name
    description
    args` + includeDeprecated("__Field", "args") + ` { ...InputValue }
    type { ...TypeRef }
    isDeprecated
    deprecationReason
  }
  inputFields` + includeDeprecated("__Type", "inputFields") + ` { ...InputValue }
  interfaces { ...TypeRef }
  enumValues(includeDeprecated: true) { name description isDeprecated deprecationReason }
  possibleTypes { ...TypeRef }
}
fragment InputValue on __InputValue {
  name
  description
  type { ...TypeRef }
  defaultValue
  ` + field("__InputValue", "isDeprecated") + `
  ` + field("__InputValue", "deprecationReason") + `
}
fragment TypeRef on __Type { kind name ` + strings.Repeat("ofType { kind name ", 9) + strings.Repeat("} ", 9) + `}`
}

// coordinate is a field of a type, or with argument, an argument of that field: the schema coordinate Type.field or
// Type.field(argument:). https://spec.graphql.org/September2025/#sec-Schema-Coordinates
type coordinate struct{ typ, field, argument string }

// introspect sends document as a query and returns its data, read as a tool's response is.
func introspect(ctx context.Context, upstream core.Upstream, security core.Security, name, document string) (json.RawMessage, error) {
	operation := Operation{Tool: core.Tool{Name: name}, Kind: Query, Document: document, Security: security}
	request, err := operation.Request(core.Arguments{Raw: json.RawMessage(`{}`)})
	if err != nil {
		return nil, err
	}
	response, err := upstream.Exchange(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("GraphQL introspection: %w", err)
	}
	answer, err := read(response)
	if err != nil {
		return nil, fmt.Errorf("GraphQL introspection: %w", err)
	}
	return answer.Data, nil
}
