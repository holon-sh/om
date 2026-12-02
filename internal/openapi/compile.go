// Package openapi is om's OpenAPI protocol: it compiles an OpenAPI 3.0–3.2 document into a core.Draft of operations,
// and each operation sends itself as an HTTP request with parameters serialized in the styles OpenAPI defines.
//
// Only this package knows OpenAPI, kin-openapi, HTTP methods and parameter styles.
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

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
)

// Draft compiles one OpenAPI 3.0–3.2 document. location resolves a relative server URL and the document's relative
// references, and transport fetches the documents it references by HTTPS URL. An operation the document describes in
// a way om cannot send is omitted with its reason; core.Finish decides the rest.
func Draft(ctx context.Context, data []byte, location *url.URL, transport http.RoundTripper) (core.Draft, error) {
	doc, err := load(ctx, data, location, transport)
	if err != nil {
		return core.Draft{}, fmt.Errorf("load OpenAPI document: %w", err)
	}
	switch doc.OpenAPIMajorMinor() {
	case "3.0", "3.1", "3.2":
	default:
		return core.Draft{}, errors.New("expected an OpenAPI 3.0, 3.1, or 3.2 document")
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
	builder := schemaBuilder{doc: doc, definitions: map[string]any{}, added: &[]string{}}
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
// documents hold into the document's components, where a schema reference may point.
//
// JSON decodes far faster as JSON than through kin-openapi's decoder, which tries YAML first, so a JSON document that
// references no other is decoded as JSON. One that does is left to kin-openapi, which then knows where it came from.
func load(ctx context.Context, data []byte, location *url.URL, transport http.RoundTripper) (*openapi3.T, error) {
	if json.Valid(data) {
		doc := &openapi3.T{}
		if err := json.Unmarshal(data, doc); err != nil {
			return nil, err
		}
		err := openapi3.NewLoader().ResolveRefsIn(doc, nil)
		if external := (*openapi3.DisallowedExternalRefError)(nil); !errors.As(err, &external) {
			return doc, err
		}
	}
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
	doc, err := loader.LoadFromDataWithPath(data, location)
	if err != nil {
		return nil, err
	}
	if len(refs.read) > 1 {
		internalize(ctx, doc)
	}
	return doc, nil
}

// internalize moves what other documents hold into doc's components, as kin-openapi's InternalizeRefs does. That
// (v0.153.0) skips a Media Type Object's itemSchema, so each response's itemSchema is in a component of om's own while
// InternalizeRefs runs, which rewrites its references as it rewrites those under schema.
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
