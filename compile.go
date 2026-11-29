package om

import (
	"context"
	"errors"
	"net/url"

	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/openapi"
)

// Source is what om compiles: an [OpenAPI] document.
type Source interface {
	draft(ctx context.Context) (core.Draft, protocol, error)
}

// OpenAPI is an OpenAPI 3.0, 3.1 or 3.2 document. Its first server is the Document's server, and its security schemes
// are the credentials each operation sends.
type OpenAPI struct {
	// Data is the document, as JSON or YAML.
	Data []byte
	// Location is where Data came from, which resolves a relative server URL. It is nil when unknown.
	Location *url.URL
}

func (o OpenAPI) draft(ctx context.Context) (core.Draft, protocol, error) {
	draft, err := openapi.Draft(ctx, o.Data, o.Location)
	return draft, openAPI, err
}

// Compiled is what one source compiles to.
type Compiled struct {
	// Document is the model a host stores and serves.
	Document Document
	// Omitted are the operations Document leaves out, each with its reason: first those the protocol cannot compile,
	// then those the rules every protocol shares leave out, each in source order.
	Omitted []Omission
}

// Omission is an operation a Document leaves out, and why. Its String is "<operation>: <reason>", where the operation
// is "GET /widgets" for OpenAPI.
type Omission = core.Omission

// Compile turns source into a Document and the operations it left out. Every protocol ends in the same rules: an
// operation is left out when its name is not an MCP tool name or is taken, when its schemas do not compile, or when an
// input it needs takes the name of an input from elsewhere in the source; operations and inputs are sorted by name; and
// only the definitions kept tools reach are stored. It fails when no operation is left.
func Compile(ctx context.Context, source Source) (Compiled, error) {
	if source == nil {
		return Compiled{}, errors.New("no source to compile")
	}
	draft, p, err := source.draft(ctx)
	if err != nil {
		return Compiled{}, err
	}
	catalog, omitted, err := core.Finish(draft)
	if err != nil {
		return Compiled{}, err
	}
	return Compiled{Document: Document{
		Title: draft.Title, Version: draft.Version, Description: draft.Description, Server: catalog.Server, Inputs: catalog.Inputs,
		format: format{p.key, p.version}, definitions: catalog.Definitions, operations: catalog.Operations,
	}, Omitted: omitted}, nil
}
