package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/holon-sh/om/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Catalog is a compiled API as core serves it: its operations, the definitions their schemas share, and the upstream
// they reach. Operations are sorted by name, and names are unique MCP tool names, when [Finish] built the catalog; a
// decoded model is checked again by [Catalog.Handler].
type Catalog struct {
	Server      string
	Inputs      []Input
	Definitions map[string]json.RawMessage
	Operations  []Operation
}

// pageBytes bounds the name, title, description and schema bytes of a tools/list page.
const pageBytes = 256 << 10

// Page is the page of tools a tools/list cursor names. The cursor is the decimal index of the page's first operation,
// so it is valid across replicas holding the same model. A cursor Page did not issue is [invalid params].
//
// [invalid params]: https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/pagination#error-handling
func (c Catalog) Page(cursor string) (*mcp.ListToolsResult, error) {
	start := 0
	if cursor != "" {
		var err error
		start, err = strconv.Atoi(cursor)
		if err != nil || start <= 0 || start >= len(c.Operations) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("invalid cursor %q", cursor)}
		}
	}
	result := &mcp.ListToolsResult{Tools: []*mcp.Tool{}, Cacheable: mcp.Cacheable{CacheScope: "public"}}
	size := 0
	for i, operation := range c.Operations[start:] {
		tool, err := c.standalone(operation)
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
// [MCP 2026-07-28]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools
func (c Catalog) Handler(implementation *mcp.Implementation, options *mcp.ServerOptions, lookup Lookup, transport http.RoundTripper) (http.Handler, error) {
	s := served{c, NewUpstream(c.Server, c.Inputs, lookup, transport)}
	server := mcp.NewServer(implementation, options)
	tools, err := c.tools()
	if err != nil {
		return nil, err
	}
	for _, t := range tools {
		if err := addTool(server, &mcp.Tool{Name: t.listing.Name, InputSchema: t.listing.InputSchema}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return s.call(ctx, t, request.Params.Arguments), nil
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

type served struct {
	Catalog
	upstream Upstream
}

type tool struct {
	Operation
	listing       Tool
	input, output *jsonschema.Schema
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func (c Catalog) tools() ([]tool, error) {
	registered := map[string]bool{}
	for _, o := range c.Operations {
		name := o.Listing().Name
		if !toolName.MatchString(name) {
			return nil, fmt.Errorf("tool %q: the name is not an MCP tool name", name)
		}
		if registered[name] {
			return nil, fmt.Errorf("tool %q is defined more than once", name)
		}
		registered[name] = true
	}
	inputs, err := c.validators(false)
	if err != nil {
		return nil, err
	}
	outputs, err := c.validators(true)
	if err != nil {
		return nil, err
	}
	tools := make([]tool, len(c.Operations))
	for i, o := range c.Operations {
		listing := o.Listing()
		tools[i] = tool{o, listing, inputs[listing.Name], outputs[listing.Name]}
	}
	return tools, nil
}

func (c Catalog) validators(result bool) (map[string]*jsonschema.Schema, error) {
	base := "urn:om:input"
	if result {
		base = "urn:om:output"
	}
	roots := map[string]any{}
	for _, o := range c.Operations {
		listing := o.Listing()
		root := listing.InputSchema
		if result {
			if listing.OutputSchema == nil {
				continue
			}
			root = listing.OutputSchema
		}
		value, err := jsonschema.UnmarshalJSON(bytes.NewReader(root))
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", listing.Name, err)
		}
		roots[listing.Name] = value
	}
	reached, err := schema.Reach(c.definition, slices.Collect(maps.Values(roots))...)
	if err != nil {
		return nil, err
	}
	definitions(reached).prune(map[string]any{"$defs": reached}, result)
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	if err := compiler.AddResource(base, map[string]any{"$defs": reached}); err != nil {
		return nil, err
	}
	validators := map[string]*jsonschema.Schema{}
	for name, root := range roots {
		definitions(reached).prune(root, result)
		rebase(root, base)
		location := base + "/" + name
		if err := compiler.AddResource(location, root); err != nil {
			return nil, err
		}
		if validators[name], err = compiler.Compile(location); err != nil {
			return nil, err
		}
	}
	return validators, nil
}

// call runs one tools/call: check the arguments, let the operation build the request, exchange it, let the operation
// read the answer, and check the structured result against the output schema.
func (s served) call(ctx context.Context, t tool, raw json.RawMessage) *mcp.CallToolResult {
	if raw == nil {
		raw = json.RawMessage("{}")
	}
	var values any
	err := json.Unmarshal(raw, &values)
	if err == nil {
		err = t.input.Validate(values)
	}
	if err != nil {
		return failure(Refusal(fmt.Sprintf("Input validation error: Invalid arguments for tool %s: %v", t.listing.Name, err)))
	}
	request, err := t.Request(Arguments{Raw: raw, Values: values.(map[string]any)})
	if err != nil {
		return failure(err)
	}
	response, err := s.upstream.Exchange(ctx, request)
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
		structured := cmp.Or(string(outcome.Structured), "null")
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(structured))
		if err == nil {
			err = t.output.Validate(value)
		}
		if err != nil {
			return failure(Refusal(fmt.Sprintf("The upstream response does not match the tool's output schema: %v", err)))
		}
		result.StructuredContent = json.RawMessage(structured)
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
