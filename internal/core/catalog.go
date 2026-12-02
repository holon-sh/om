package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/holon-sh/om/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Catalog is a compiled API as core serves it: its operations, its event types, the definitions their schemas share,
// and the upstream they reach. Operations are sorted by name, and names are unique MCP tool names, when [Finish] built
// the catalog, and so are Events among themselves; a decoded model is checked again by [Catalog.Handler].
type Catalog struct {
	Server      string
	Inputs      []Input
	Definitions map[string]json.RawMessage
	Operations  []Operation
	// Events are the event types, each with the way its protocol reads the API's stream. tools/list pages
	// Operations and events/list pages Events, each by index, so neither list holds what the other lists.
	Events []Subscription
}

// pageBytes bounds the name, title, description and schema bytes of a tools/list page, and an output schema on it.
const pageBytes = 256 << 10

// Page is the page of tools a tools/list cursor names. The cursor is the decimal index of the page's first operation,
// so it is valid across replicas holding the same model. A cursor Page did not issue is [invalid params].
//
// [invalid params]: https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/pagination#error-handling
func (c Catalog) Page(cursor string) (*mcp.ListToolsResult, error) {
	tools, next, err := paged(c.Operations, cursor, func(o Operation) (*mcp.Tool, int, error) {
		tool, err := c.standalone(o)
		return listed(tool, o.Annotations()), len(tool.Name) + len(tool.Title) + len(tool.Description) + len(tool.InputSchema) + len(tool.OutputSchema), err
	})
	if err != nil {
		return nil, err
	}
	return &mcp.ListToolsResult{Tools: tools, NextCursor: next, Cacheable: mcp.Cacheable{CacheScope: "public", TTLMs: 60_000}}, nil
}

// paged lists the page of items a cursor names: from the item at the cursor's index, as many as fit in pageBytes of
// the sizes list gives them, and at least one, with the cursor of the next page, or none after the last.
func paged[T, L any](items []T, cursor string, list func(T) (L, int, error)) ([]L, string, error) {
	start := 0
	if cursor != "" {
		var err error
		start, err = strconv.Atoi(cursor)
		if err != nil || start <= 0 || start >= len(items) {
			return nil, "", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("invalid cursor %q", cursor)}
		}
	}
	page, size := []L{}, 0
	for i, item := range items[start:] {
		listed, bytes, err := list(item)
		if err != nil {
			return nil, "", err
		}
		if size += bytes; i > 0 && size > pageBytes {
			return page, strconv.Itoa(start + i), nil
		}
		page = append(page, listed)
	}
	return page, "", nil
}

// Tool is the MCP tool named name, standalone: its schemas carry the definitions they reach as local $defs. It is nil
// when the catalog has no such tool.
func (c Catalog) Tool(name string) (*mcp.Tool, error) {
	index := slices.IndexFunc(c.Operations, func(o Operation) bool { return o.Listing().Name == name })
	if index < 0 {
		return nil, nil
	}
	tool, err := c.standalone(c.Operations[index])
	if err != nil {
		return nil, err
	}
	return listed(tool, c.Operations[index].Annotations()), nil
}

func listed(t Tool, annotations *mcp.ToolAnnotations) *mcp.Tool {
	tool := &mcp.Tool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema, Annotations: annotations}
	if t.OutputSchema != nil {
		tool.OutputSchema = t.OutputSchema
	}
	return tool
}

// Handler serves the catalog's operations as MCP tools over Streamable HTTP, statelessly, as implementation. It is the
// only place a stored model fails structurally: a bad name, a duplicate, or a schema that does not compile fails the
// whole catalog with an error, never a panic.
//
// It pages tools/list itself and answers tools/call through the SDK's tool dispatch, which gives the result the
// resultType that [MCP 2026-07-28] clients require.
//
// A catalog with event types also serves the Events extension, by push: the SDK answers events/list and refuses the
// other delivery modes ([Catalog.offerEvents]), and [streams] answers events/stream. options must then declare
// [EventsExtension], which om.Document.Implementation does.
//
// [MCP 2026-07-28]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools
func (c Catalog) Handler(implementation *mcp.Implementation, options *mcp.ServerOptions, lookup Lookup, transport http.RoundTripper) (http.Handler, error) {
	upstream := NewUpstream(c.Server, c.Inputs, lookup, transport)
	compiler := c.compiler()
	tools, err := compileEach(c.Operations, "tool", func(o Operation) string { return o.Listing().Name }, compiler.compile)
	if err != nil {
		return nil, err
	}
	events, err := compileEach(c.Events, "event type", func(s Subscription) string { return s.Listing().Name }, compiler.subscription)
	if err != nil {
		return nil, err
	}
	server := mcp.NewServer(implementation, options)
	for _, t := range tools {
		listing := t.Listing()
		if err := addTool(server, &mcp.Tool{Name: listing.Name, InputSchema: listing.InputSchema}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return t.call(ctx, upstream, request.Params.Arguments), nil
		}); err != nil {
			return nil, err
		}
	}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if request, ok := request.(*mcp.ListToolsRequest); ok {
				if request.Params == nil {
					return c.Page("")
				}
				return c.Page(request.Params.Cursor)
			}
			return next(ctx, method, request)
		}
	})
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, Logger: slog.Default(),
	})
	if len(events) == 0 {
		return sdk, nil
	}
	if err := c.offerEvents(server); err != nil {
		return nil, err
	}
	return streams{events: events, upstream: upstream, sdk: sdk}, nil
}

func addTool(server *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandler) (err error) {
	defer func() {
		if refused := recover(); refused != nil {
			err = fmt.Errorf("%v", refused)
		}
	}()
	server.AddTool(tool, handler)
	return nil
}

type tool struct {
	Operation
	input, output *jsonschema.Schema
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// compileEach is, by name, what compile makes of each of a stored model's tools or event types, which kind names. It
// is where a stored model fails structurally: a name used twice, a name that is not an MCP tool name, or a schema that
// does not compile.
func compileEach[T, C any](items []T, kind string, name func(T) string, compile func(T, string) (C, error)) (map[string]C, error) {
	compiled := make(map[string]C, len(items))
	for _, item := range items {
		name := name(item)
		if _, taken := compiled[name]; taken {
			return nil, fmt.Errorf("%s %q is defined more than once", kind, name)
		}
		var err error
		if compiled[name], err = compile(item, name); err != nil {
			return nil, fmt.Errorf("%s %q: %w", kind, name, err)
		}
	}
	return compiled, nil
}

// call runs one tools/call through upstream.
func (t tool) call(ctx context.Context, upstream Upstream, raw json.RawMessage) *mcp.CallToolResult {
	raw, err := arguments(t.input, raw)
	if err != nil {
		return failure(Refusal(fmt.Sprintf("Input validation error: Invalid arguments for tool %s: %v", t.Listing().Name, err)))
	}
	request, err := t.Request(raw)
	if err != nil {
		return failure(err)
	}
	response, err := upstream.Exchange(ctx, request)
	if err != nil {
		return failure(err)
	}
	outcome, err := t.Result(response)
	if err != nil {
		return failure(err)
	}
	result := &mcp.CallToolResult{}
	if outcome.Text != "" {
		result.Content = []mcp.Content{&mcp.TextContent{Text: outcome.Text}}
	}
	if t.output != nil {
		if err := conforms(t.output, outcome.Structured); err != nil {
			return failure(Refusal(fmt.Sprintf("The upstream response does not match the tool's output schema: %v", err)))
		}
		result.StructuredContent = outcome.Structured
	}
	return result
}

// arguments are the arguments a client sent, an empty object when it sent none, once they satisfy input.
func arguments(input *jsonschema.Schema, raw json.RawMessage) (json.RawMessage, error) {
	if raw == nil {
		raw = json.RawMessage("{}")
	}
	var values any
	err := json.Unmarshal(raw, &values)
	if err == nil {
		err = input.Validate(values)
	}
	return raw, err
}

// conforms checks a result the API gave against its schema, every digit of its numbers kept.
func conforms(result *jsonschema.Schema, data json.RawMessage) error {
	value, err := schema.Unmarshal(data)
	if err == nil {
		err = result.Validate(value)
	}
	return err
}

func failure(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(refusalOf(err))}}, IsError: true}
}

// refusalOf is what a client reads for err: its text when it is a [Refusal], and otherwise no detail.
func refusalOf(err error) Refusal {
	var refused Refusal
	if !errors.As(err, &refused) {
		refused = "Could not complete the upstream request."
	}
	return refused
}
