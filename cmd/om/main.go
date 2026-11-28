package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	mcphttp "github.com/holon-sh/mcp-bridge/http"
	"github.com/holon-sh/mcp-bridge/proxy"
	"github.com/holon-sh/om/compile"
	"github.com/holon-sh/om/discover"
)

func main() {
	if len(os.Args) != 3 || os.Args[1] != "serve" {
		fmt.Fprintln(os.Stderr, "Usage: om serve <OpenAPI path, or HTTPS URL of an OpenAPI document or an API>")
		os.Exit(2)
	}
	if err := serve(context.Background(), os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "om:", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, source string) error {
	data, location, err := load(ctx, source)
	if err != nil {
		return err
	}
	compiled, err := compile.Compile(ctx, data, location)
	if err != nil {
		return err
	}
	document := compiled.Document
	for _, omission := range compiled.Omitted {
		fmt.Fprintln(os.Stderr, "Skipped", omission)
	}
	for _, input := range document.Inputs {
		if _, set := os.LookupEnv(input.Name); input.Default == nil && !set {
			fmt.Fprintln(os.Stderr, "Set", input.Name, "to supply credentials for tools that need it.")
		}
	}
	handler, err := document.Handler(func(_ context.Context, name string) (string, bool) { return os.LookupEnv(name) }, http.DefaultTransport)
	if err != nil {
		return err
	}
	host := cmp.Or(os.Getenv("HOST"), "127.0.0.1")
	listener, err := net.Listen("tcp", net.JoinHostPort(host, cmp.Or(os.Getenv("PORT"), "3000")))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcphttp.WithLegacyClients(handler, proxy.MaxMessageBytes, func(_ *http.Request, call proxy.Request) (json.RawMessage, error) {
		for _, o := range document.Operations {
			if o.Name == call.Name {
				return o.InputSchema, nil
			}
		}
		return nil, nil
	}))
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	fmt.Printf("MCP server listening at http://%s/mcp\n", net.JoinHostPort(host, port))
	return http.Serve(listener, mux)
}

func load(ctx context.Context, source string) ([]byte, *url.URL, error) {
	if !strings.Contains(source, "://") {
		file, err := os.Open(source)
		if err != nil {
			return nil, nil, err
		}
		defer file.Close()
		data, err := discover.Read(file)
		return data, nil, err
	}
	target, err := discover.ParseTarget(source)
	if err != nil {
		return nil, nil, err
	}
	found, err := discover.Find(ctx, http.DefaultTransport, target)
	if err != nil {
		return nil, nil, err
	}
	for _, step := range found.Trail[1:] {
		if step.Err != nil {
			fmt.Fprintln(os.Stderr, "Could not request", step.URL, "by", step.Via+":", step.Err)
		} else {
			fmt.Fprintln(os.Stderr, "Found", step.URL, "by", step.Via)
		}
	}
	return found.Data, found.Location, nil
}
