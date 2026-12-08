package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/holon-sh/om/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Catalog is a compiled API's tools and event types as core serves them: its operations, its subscriptions and the
// definitions their schemas share. Operations are sorted by name, and names are unique MCP tool names, when [Finish]
// built the catalog; a decoded model is checked again by [Catalog.Handler]. None changes once a tool or event type has
// been listed, since every holder of the catalog shares the listing it derives from them.
type Catalog struct {
	Definitions map[string]json.RawMessage
	Operations  []Operation
	Events      []Subscription

	once    sync.Once
	listing *listing
	checked bool
	events  map[string]eventType
}

// pageBytes bounds the name, title, description and schema bytes of a tools/list page, and an output schema on it.
const pageBytes = 256 << 10

// Page is the page of tools a tools/list cursor names. The cursor is the decimal index of the page's first operation,
// so it is valid across replicas holding the same model. A cursor Page did not issue is [invalid params].
//
// [invalid params]: https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/pagination#error-handling
func (c *Catalog) Page(cursor string) (*mcp.ListToolsResult, error) {
	tools, next, err := paged(c.Operations, cursor, func(i int, o Operation) (*mcp.Tool, int, error) {
		tool, err := c.standalone(i)
		return listed(tool, o.Annotations()), len(tool.Name) + len(tool.Title) + len(tool.Description) + len(tool.InputSchema) + len(tool.OutputSchema), err
	})
	if err != nil {
		return nil, err
	}
	return &mcp.ListToolsResult{Tools: tools, NextCursor: next, Cacheable: mcp.Cacheable{CacheScope: "public", TTLMs: 60_000}}, nil
}

func paged[T, L any](items []T, cursor string, list func(int, T) (L, int, error)) ([]L, string, error) {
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
		listed, bytes, err := list(start+i, item)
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
func (c *Catalog) Tool(name string) (*mcp.Tool, error) {
	index := slices.IndexFunc(c.Operations, func(o Operation) bool { return o.Listing().Name == name })
	if index < 0 {
		return nil, nil
	}
	tool, err := c.standalone(index)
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
func (c *Catalog) Handler(implementation *mcp.Implementation, options *mcp.ServerOptions, upstream Upstream) (http.Handler, error) {
	events, err := c.check()
	if err != nil {
		return nil, err
	}
	schemas := &schemaCache{catalog: c}
	objectSchema := json.RawMessage(`{"type":"object"}`)
	server := mcp.NewServer(implementation, options)
	for _, o := range c.Operations {
		t := &tool{Operation: o}
		if err := addTool(server, &mcp.Tool{Name: o.Listing().Name, InputSchema: objectSchema}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			schemas.ensure(t)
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
	s := streams{events: events, upstream: upstream, sdk: sdk}
	if err := c.offerEvents(server, s); err != nil {
		return nil, err
	}
	return s, nil
}

type schemaCache struct {
	catalog  *Catalog
	mu       sync.Mutex
	compiler *compiler
}

func (s *schemaCache) ensure(t *tool) {
	t.once.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.compiler == nil {
			built := s.catalog.compiler()
			s.compiler = &built
		}
		listing := t.Listing()
		t.input, t.output, _ = s.compiler.schemas(listing.Name, listing.Name, listing.InputSchema, "output", listing.OutputSchema)
	})
}

// Caller invokes a catalog's tools directly, without MCP HTTP framing.
type Caller struct {
	schemas  schemaCache
	upstream Upstream
	byName   map[string]*tool
}

// Caller checks the catalog and returns a Caller backed by upstream, compiling each tool's schemas lazily on first call.
func (c *Catalog) Caller(upstream Upstream) (*Caller, error) {
	if _, err := c.check(); err != nil {
		return nil, err
	}
	byName := make(map[string]*tool, len(c.Operations))
	for _, o := range c.Operations {
		byName[o.Listing().Name] = &tool{Operation: o}
	}
	return &Caller{schemas: schemaCache{catalog: c}, upstream: upstream, byName: byName}, nil
}

// Call invokes the named tool with arguments and returns its MCP CallToolResult.
func (c *Caller) Call(ctx context.Context, name string, arguments json.RawMessage) (*mcp.CallToolResult, error) {
	t, ok := c.byName[name]
	if !ok {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", name)}
	}
	c.schemas.ensure(t)
	return t.call(ctx, c.upstream, arguments), nil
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
	once          sync.Once
	input, output *jsonschema.Schema
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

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
func (t *tool) call(ctx context.Context, upstream Upstream, raw json.RawMessage) *mcp.CallToolResult {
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
	switch {
	case !utf8.ValidString(outcome.Text):
		result.Content = []mcp.Content{binary([]byte(outcome.Text), response)}
	case outcome.Text != "":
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

// binary is data as a tool result's [image], [audio] or else [embedded resource] content, of the response's
// Content-Type, which is [application/octet-stream] when it has none. The resource's URI leaves out the query, which
// may carry a credential.
//
// [image]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools#image-content
// [audio]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools#audio-content
// [embedded resource]: https://modelcontextprotocol.io/specification/2026-07-28/server/tools#embedded-resources
// [application/octet-stream]: https://www.rfc-editor.org/rfc/rfc9110.html#section-8.3-5
func binary(data []byte, response Response) mcp.Content {
	mediaType := response.Header.Get("Content-Type")
	parsed, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		mediaType, parsed = "application/octet-stream", "application/octet-stream"
	}
	switch kind, _, _ := strings.Cut(parsed, "/"); kind {
	case "image":
		return &mcp.ImageContent{Data: data, MIMEType: mediaType}
	case "audio":
		return &mcp.AudioContent{Data: data, MIMEType: mediaType}
	}
	uri := *response.URL
	uri.RawQuery = ""
	return &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: uri.String(), MIMEType: mediaType, Blob: data}}
}

func arguments(input *jsonschema.Schema, raw json.RawMessage) (json.RawMessage, error) {
	if raw == nil {
		raw = json.RawMessage("{}")
	}
	return raw, conforms(input, raw)
}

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

func refusalOf(err error) Refusal {
	var refused Refusal
	if !errors.As(err, &refused) {
		refused = "Could not complete the upstream request."
	}
	return refused
}
