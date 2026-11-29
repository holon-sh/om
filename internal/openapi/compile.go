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
	"net/url"
	"slices"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3conv"
	"github.com/holon-sh/om/internal/core"
)

// Draft compiles one OpenAPI 3.0–3.2 document. location resolves a relative server URL. An operation the document
// describes in a way om cannot send is omitted with its reason; core.Finish decides the rest.
func Draft(ctx context.Context, data []byte, location *url.URL) (core.Draft, error) {
	doc, err := load(ctx, data)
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
	builder := schemaBuilder{doc: doc, openAPI30: doc.IsOpenAPI30(), definitions: map[string]any{}, added: &[]string{}}
	if builder.openAPI30 {
		openapi3conv.Upgrade(doc)
	}
	paths := doc.Paths.Map()
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		item := paths[path]
		methods := item.Operations()
		for _, method := range slices.Sorted(maps.Keys(methods)) {
			where := method + " " + path
			operation, needs, err := compileOperation(builder, item, methods[method], method, path)
			if err != nil {
				draft.Omitted = append(draft.Omitted, core.Omission{Operation: where, Reason: err.Error()})
				continue
			}
			draft.Candidates = append(draft.Candidates, core.Candidate{Operation: operation, Needs: needs, Where: where})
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

func load(ctx context.Context, data []byte) (*openapi3.T, error) {
	loader := openapi3.NewLoader()
	loader.Context = ctx
	if !json.Valid(data) {
		return loader.LoadFromData(data)
	}
	doc := &openapi3.T{}
	if err := json.Unmarshal(data, doc); err != nil {
		return nil, err
	}
	return doc, loader.ResolveRefsIn(doc, nil)
}
