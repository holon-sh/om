package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"

	"github.com/holon-sh/om/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Catalog is a compiled API's tools as core serves them: its operations and the definitions their schemas share.
// Operations are sorted by name, and names are unique MCP tool names, when [Finish] built the catalog; a decoded model
// is checked again by [Catalog.Handler].
type Catalog struct {
	definitions map[string]json.RawMessage
	operations  []Operation
	// listing is the catalog's tools as tools/list shows them, made when first asked for.
	listing func() *listing
}

// NewCatalog is the catalog of operations, whose schemas share definitions. Neither may change afterwards.
func NewCatalog(definitions map[string]json.RawMessage, operations []Operation) *Catalog {
	c := &Catalog{definitions: definitions, operations: operations}
	c.listing = sync.OnceValue(c.list)
	return c
}

// Definitions and Operations are what the catalog was made of, for its model's JSON.
func (c *Catalog) Definitions() map[string]json.RawMessage { return c.definitions }
func (c *Catalog) Operations() []Operation                 { return c.operations }

// pageBytes bounds the name, title, description and schema bytes of a tools/list page, and an output schema on it.
const pageBytes = 256 << 10

// Page is the page of tools a tools/list cursor names. The cursor is the decimal index of the page's first operation,
// so it is valid across replicas holding the same model. A cursor Page did not issue is [invalid params].
//
// [invalid params]: https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/pagination#error-handling
func (c *Catalog) Page(cursor string) (*mcp.ListToolsResult, error) {
	start := 0
	if cursor != "" {
		var err error
		start, err = strconv.Atoi(cursor)
		if err != nil || start <= 0 || start >= len(c.operations) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("invalid cursor %q", cursor)}
		}
	}
	result := &mcp.ListToolsResult{Tools: []*mcp.Tool{}, Cacheable: mcp.Cacheable{CacheScope: "public", TTLMs: 60_000}}
	size := 0
	for i, operation := range c.operations[start:] {
		tool, err := c.standalone(start + i)
		if err != nil {
			return nil, err
		}
		size += len(tool.Name) + len(tool.Title) + len(tool.Description) + len(tool.InputSchema) + len(tool.OutputSchema)
		if i > 0 && size > pageBytes {
			result.NextCursor = strconv.Itoa(start + i)
			break
		}
		result.Tools = append(result.Tools, listed(tool, operation.Annotations()))
	}
	return result, nil
}

// Tool is the MCP tool named name, standalone: its schemas carry the definitions they reach as local $defs. It is nil
// when the catalog has no such tool.
func (c *Catalog) Tool(name string) (*mcp.Tool, error) {
	index, found := c.listing().positions[name]
	if !found {
		return nil, nil
	}
	tool, err := c.standalone(index)
	if err != nil {
		return nil, err
	}
	return listed(tool, c.operations[index].Annotations()), nil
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
// [MCP 2026-07-28]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools
func (c *Catalog) Handler(implementation *mcp.Implementation, options *mcp.ServerOptions, upstream Upstream) (http.Handler, error) {
	server := mcp.NewServer(implementation, options)
	tools, err := c.tools()
	if err != nil {
		return nil, err
	}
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
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, Logger: slog.Default(),
	}), nil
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

func (c *Catalog) tools() ([]tool, error) {
	compiler := newCompiler(c.definitions)
	registered := map[string]bool{}
	tools := make([]tool, len(c.operations))
	for i, o := range c.operations {
		name := o.Listing().Name
		if registered[name] {
			return nil, fmt.Errorf("tool %q is defined more than once", name)
		}
		registered[name] = true
		var err error
		if tools[i], err = compiler.compile(o, name); err != nil {
			return nil, fmt.Errorf("tool %q: %w", name, err)
		}
	}
	return tools, nil
}

// call runs one tools/call through upstream.
func (t tool) call(ctx context.Context, upstream Upstream, raw json.RawMessage) *mcp.CallToolResult {
	if raw == nil {
		raw = json.RawMessage("{}")
	}
	var values any
	err := json.Unmarshal(raw, &values)
	if err == nil {
		err = t.input.Validate(values)
	}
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
		value, err := schema.Unmarshal(outcome.Structured)
		if err == nil {
			err = t.output.Validate(value)
		}
		if err != nil {
			return failure(Refusal(fmt.Sprintf("The upstream response does not match the tool's output schema: %v", err)))
		}
		result.StructuredContent = outcome.Structured
	}
	return result
}

func failure(err error) *mcp.CallToolResult {
	var refused Refusal
	if !errors.As(err, &refused) {
		refused = "Could not complete the upstream request."
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(refused)}}, IsError: true}
}
