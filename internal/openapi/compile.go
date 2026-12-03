// Package openapi is om's OpenAPI protocol: it compiles an OpenAPI 3.0–3.2 or [Swagger 2.0] document into a core.Draft
// of operations, and each operation sends itself as an HTTP request with parameters serialized in the styles OpenAPI
// defines.
//
// Only this package knows OpenAPI, kin-openapi, HTTP methods and parameter styles.
//
// [Swagger 2.0]: https://spec.openapis.org/oas/v2.0.html
package openapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
)

// Draft compiles one OpenAPI 3.0–3.2 or Swagger 2.0 document. location resolves a relative server URL and the
// document's relative references, and transport fetches the documents it references by HTTPS URL and the metadata of
// the authorization servers its OAuth 2.0 schemes do not name. An operation the document describes in a way om cannot
// send is omitted with its reason; core.Finish decides the rest.
func Draft(ctx context.Context, data []byte, location *url.URL, transport http.RoundTripper) (core.Draft, error) {
	doc, err := load(ctx, data, location, transport)
	if err != nil {
		return core.Draft{}, fmt.Errorf("load OpenAPI document: %w", err)
	}
	switch doc.OpenAPIMajorMinor() {
	case "3.0", "3.1", "3.2":
	default:
		return core.Draft{}, errors.New("expected an OpenAPI 3.0, 3.1, or 3.2 document, or a Swagger 2.0 document")
	}
	if doc.Info == nil {
		return core.Draft{}, errors.New("OpenAPI document has no info object")
	}
	server, inputs, err := resolveServer(doc.Servers, location)
	if err != nil {
		return core.Draft{}, err
	}
	draft := core.Draft{
		Title: doc.Info.Title, Version: doc.Info.Version, Description: doc.Info.Description, Server: server, Inputs: inputs,
	}
	discoverIssuers(ctx, doc, server, transport)
	builder := schemaBuilder{doc: doc, location: location, server: server, definitions: map[string]any{}, added: &[]string{}}
	paths := doc.Paths.Map()
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		item := paths[path]
		methods := item.Operations()
		for _, method := range slices.Sorted(maps.Keys(methods)) {
			where := method + " " + path
			operation, needs, err := compileOperation(builder, item, methods[method], method, path)
			var event *Subscription
			tool := true
			if err == nil {
				event, tool, err = eventStream(builder, item, methods[method], method, path)
			}
			if err != nil {
				draft.Omitted = append(draft.Omitted, core.Omission{Operation: where, Reason: err.Error()})
				continue
			}
			if tool {
				draft.Candidates = append(draft.Candidates, core.Candidate[core.Operation]{Value: operation, Needs: needs, Where: where})
			}
			if event != nil {
				draft.Events = append(draft.Events, core.Candidate[core.Subscription]{Value: *event, Needs: needs, Where: where})
			}
		}
	}
	draft.Definitions = make(map[string]json.RawMessage, len(builder.definitions))
	for name, definition := range builder.definitions {
		if draft.Definitions[name], err = json.Marshal(definition); err != nil {
			return core.Draft{}, err
		}
	}
	return draft, nil
}

// load reads the document and every document it references, within core.DocumentTimeout. It moves what other
// documents hold into the document's components, where a schema reference may point. A [Swagger Object] is converted
// to OpenAPI 3.0 by kin-openapi.
//
// [Swagger Object]: https://spec.openapis.org/oas/v2.0.html#swagger-object
func load(ctx context.Context, data []byte, location *url.URL, transport http.RoundTripper) (*openapi3.T, error) {
	if location == nil {
		location = &url.URL{} // the empty base, against which a relative reference stays relative
	}
	ctx, cancel := context.WithTimeout(ctx, core.DocumentTimeout)
	defer cancel()
	refs := &references{
		location: location, transport: transport, left: core.DocumentLimit - len(data), read: map[string][]byte{location.String(): data},
	}
	loader := openapi3.NewLoader()
	loader.Context = ctx
	loader.ReadFromURIFunc = refs.readURI
	loader.JoinFunc = (*url.URL).ResolveReference
	doc, err := decode(data, location, loader)
	if err == nil && swagger(doc) {
		v2 := &openapi2.T{}
		if err = openapi2.UnmarshalFromData(data, v2); err == nil {
			doc, err = openapi2conv.ToV3WithLoader(v2, loader, location)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(refs.read) > 1 {
		internalize(ctx, doc)
	}
	return doc, nil
}

// JSON decodes far faster as JSON than through kin-openapi's decoder, which tries YAML first, so a JSON document that
// references no other is decoded as JSON. One that does is left to kin-openapi, which then knows where it came from.
func decode(data []byte, location *url.URL, loader *openapi3.Loader) (*openapi3.T, error) {
	if json.Valid(data) {
		doc := &openapi3.T{}
		if err := json.Unmarshal(data, doc); err != nil || swagger(doc) {
			return doc, err
		}
		err := openapi3.NewLoader().ResolveRefsIn(doc, nil)
		if external := (*openapi3.DisallowedExternalRefError)(nil); !errors.As(err, &external) {
			return doc, err
		}
	}
	return loader.LoadFromDataWithPath(data, location)
}

// swagger reports whether doc is a [Swagger Object], whose swagger field OpenAPI 3 leaves among its extensions.
//
// [Swagger Object]: https://spec.openapis.org/oas/v2.0.html#swagger-object
func swagger(doc *openapi3.T) bool {
	return doc.Extensions["swagger"] == "2.0"
}

// internalize is kin-openapi's InternalizeRefs, which skips a Media Type Object's [itemSchema], made to reach it.
//
// [itemSchema]: https://spec.openapis.org/oas/v3.2.0.html#media-type-object
func internalize(ctx context.Context, doc *openapi3.T) {
	const items = "om itemSchemas"
	held := &openapi3.Schema{}
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			for _, response := range op.Responses.Map() {
				for _, media := range response.Value.Content {
					if media.ItemSchema != nil {
						held.AnyOf = append(held.AnyOf, media.ItemSchema)
					}
				}
			}
		}
	}
	if doc.Components == nil {
		doc.Components = &openapi3.Components{}
	}
	if doc.Components.Schemas == nil {
		doc.Components.Schemas = openapi3.Schemas{}
	}
	doc.Components.Schemas[items] = &openapi3.SchemaRef{Value: held}
	doc.InternalizeRefs(ctx, nil)
	delete(doc.Components.Schemas, items)
}
