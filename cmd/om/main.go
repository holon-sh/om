package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	mcphttp "github.com/holon-sh/mcp-bridge/http"
	"github.com/holon-sh/mcp-bridge/proxy"
	"github.com/holon-sh/om"
	"github.com/holon-sh/om/discover"
)

const usage = `Usage:
  om serve [-search[=false]] <OpenAPI path, or HTTPS URL of an OpenAPI document or an API>
  om serve [-search[=false]] [-schema <file>] [-bearer | -header <name>] <GraphQL endpoint> <operations file>...`

func main() {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, usage)
		flags.PrintDefaults()
	}
	// An empty -schema or -header is refused as it is parsed, so it cannot pass for an unset one: a script whose variable
	// is empty would otherwise introspect, or send no credential, without a word.
	var schema, header string
	set := func(value *string) func(string) error {
		return func(given string) error {
			if given == "" {
				return errors.New("is empty")
			}
			*value = given
			return nil
		}
	}
	flags.Func("schema", "the GraphQL schema, as SDL or an introspection result; read by introspection when unset", set(&schema))
	bearer := flags.Bool("bearer", false, "send OM_TOKEN to the GraphQL API as a bearer token")
	flags.Func("header", "send OM_<NAME> to the GraphQL API in this header", set(&header))
	var search *bool
	flags.BoolFunc("search", "list search, describe and call instead of every tool; when unset, only if the tools do not fit on one page of tools/list", func(given string) error {
		on, err := strconv.ParseBool(given)
		search = &on
		return err
	})
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		flags.Usage()
		os.Exit(2)
	}
	flags.Parse(os.Args[2:])
	ctx := context.Background()
	_, gogc := os.LookupEnv("GOGC")
	_, limit := os.LookupEnv("GOMEMLIMIT")
	if !gogc && !limit {
		debug.SetGCPercent(70)
	}
	compiled, err := compile(ctx, flags.Args(), schema, *bearer, header)
	if errors.Is(err, errUsage) {
		flags.Usage()
		os.Exit(2)
	}
	if err == nil {
		if !gogc && !limit {
			// Reuse already-reserved memory for stateless serving, bounded by a [soft memory limit].
			//
			// [soft memory limit]: https://tip.golang.org/doc/gc-guide#Memory_limit
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			debug.SetMemoryLimit(max(int64(stats.Sys), 96<<20))
			debug.SetGCPercent(500)
		}
		err = serve(compiled, search)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "om:", err)
		os.Exit(1)
	}
}

func lookup(_ context.Context, name string) (string, bool) { return os.LookupEnv(name) }

var errUsage = errors.New("usage")

// compile compiles the one source the arguments name: an OpenAPI description when there is one argument and no GraphQL
// flag, and otherwise a GraphQL endpoint followed by its operations files. The GraphQL schema is the -schema file, or
// the endpoint's answer to introspection, asked with the credential the tools will send.
func compile(ctx context.Context, args []string, schema string, bearer bool, header string) (om.Compiled, error) {
	var credential om.Credential
	switch {
	case bearer && header != "":
		return om.Compiled{}, errUsage
	case bearer:
		credential = om.BearerToken{}
	case header != "":
		credential = om.APIKeyHeader{Name: header}
	}
	switch {
	case len(args) == 1 && schema == "" && credential == nil:
		return compileOpenAPI(ctx, args[0])
	case len(args) < 2:
		return om.Compiled{}, errUsage
	}
	source := om.GraphQL{Endpoint: args[0], Operations: map[string][]byte{}, Credential: credential}
	for _, path := range args[1:] {
		data, err := os.ReadFile(path)
		if err != nil {
			return om.Compiled{}, err
		}
		source.Operations[path] = data
	}
	var err error
	if schema != "" {
		source.Schema, err = os.ReadFile(schema)
	} else {
		source.Schema, err = om.Introspect(ctx, source.Endpoint, source.Credential, lookup, http.DefaultTransport)
	}
	if err != nil {
		return om.Compiled{}, err
	}
	return om.Compile(ctx, source)
}

func serve(compiled om.Compiled, search *bool) error {
	document := compiled.Document
	for _, omission := range compiled.Omitted {
		fmt.Fprintln(os.Stderr, "Skipped", omission)
	}
	for _, input := range document.Inputs {
		if _, set := os.LookupEnv(input.Name); input.Default == nil && !set {
			fmt.Fprintln(os.Stderr, "Set", input.Name, "to supply credentials for tools that need it.")
		}
	}
	endpoint, err := handler(document, search)
	if err != nil {
		return err
	}
	host := cmp.Or(os.Getenv("HOST"), "127.0.0.1")
	listener, err := net.Listen("tcp", net.JoinHostPort(host, cmp.Or(os.Getenv("PORT"), "3000")))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", endpoint)
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	fmt.Printf("MCP server listening at http://%s/mcp\n", net.JoinHostPort(host, port))
	return http.Serve(listener, mux)
}

// handler serves document's tools, or search, describe and call in their place when search is set, or, when it is
// unset, when the tools do not fit on one page of tools/list.
func handler(document om.Document, search *bool) (http.Handler, error) {
	upstream := http.DefaultTransport.(*http.Transport).Clone()
	upstream.MaxIdleConnsPerHost = 100
	served, err := document.Handler(lookup, upstream)
	if err != nil {
		return nil, err
	}
	if search == nil {
		page, err := document.Tools("")
		if err != nil {
			return nil, err
		}
		if search = new(page.NextCursor != ""); *search {
			fmt.Fprintln(os.Stderr, "The tools do not fit on one page, so clients see search, describe and call. Pass -search=false to list every tool.")
		}
	}
	if *search {
		served = mcphttp.WithSearch(served, proxy.MaxMessageBytes)
	}
	return mcphttp.WithLegacyClients(served, proxy.MaxMessageBytes, func(_ *http.Request, call proxy.Request) (json.RawMessage, error) {
		tool, err := document.Tool(call.Name)
		if err != nil || tool == nil {
			return nil, err
		}
		return tool.InputSchema.(json.RawMessage), nil
	}), nil
}

func compileOpenAPI(ctx context.Context, source string) (om.Compiled, error) {
	if !strings.Contains(source, "://") {
		path, err := filepath.Abs(source)
		if err != nil {
			return om.Compiled{}, err
		}
		file, err := os.Open(path)
		if err != nil {
			return om.Compiled{}, err
		}
		defer file.Close()
		data, err := discover.Read(file)
		if err != nil {
			return om.Compiled{}, err
		}
		location := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
		return om.Compile(ctx, om.OpenAPI{Data: data, Location: location, Transport: http.DefaultTransport})
	}
	target, err := discover.ParseTarget(source)
	if err != nil {
		return om.Compiled{}, err
	}
	offers := discover.Offers(ctx, http.DefaultTransport, target)
	chosen, err := choose(target, offers)
	if err != nil {
		return om.Compiled{}, err
	}
	if chosen.String() != target.String() {
		fmt.Fprintln(os.Stderr, "Found", chosen)
	}
	data, at, err := discover.Get(ctx, http.DefaultTransport, chosen)
	if err != nil {
		return om.Compiled{}, err
	}
	compiled, err := om.Compile(ctx, om.OpenAPI{Data: data, Location: at.URL(), Transport: http.DefaultTransport})
	if err != nil && len(offers) == 0 {
		err = fmt.Errorf("no OpenAPI document om can serve was found at %s or advertised by it; pass the URL of the API's OpenAPI document (this URL itself: %w)", target, err)
	}
	return compiled, err
}

// choose is the description to serve for target among the offers it publishes: the first whose API is target, else
// the only one, else, with none, target itself, for compile to judge. Several offers, none of them for target, are an
// error listing them.
func choose(target discover.Target, offers []discover.Offer) (discover.Target, error) {
	for _, offer := range offers {
		if offer.API != nil && same(offer.API, target.URL()) {
			return offer.URL, nil
		}
	}
	switch len(offers) {
	case 0:
		return target, nil
	case 1:
		return offers[0].URL, nil
	}
	var message strings.Builder
	fmt.Fprintf(&message, "%s publishes %d OpenAPI descriptions; pass one of:", target, len(offers))
	for _, offer := range offers {
		fmt.Fprintf(&message, "\n  %s", offer.URL)
		if offer.Title != "" {
			fmt.Fprintf(&message, " (%s)", offer.Title)
		}
	}
	return discover.Target{}, errors.New(message.String())
}

// same reports whether a and b name the same API: scheme and host compare case-insensitively ([RFC 3986 §6.2.2.1]),
// and one trailing slash on the path is ignored.
//
// [RFC 3986 §6.2.2.1]: https://www.rfc-editor.org/rfc/rfc3986.html#section-6.2.2.1
func same(a, b *url.URL) bool {
	normal := func(u *url.URL) string {
		n := *u
		n.Scheme, n.Host = strings.ToLower(n.Scheme), strings.ToLower(n.Host)
		n.Path, n.RawPath = strings.TrimSuffix(n.Path, "/"), strings.TrimSuffix(n.RawPath, "/")
		return n.String()
	}
	return normal(a) == normal(b)
}
