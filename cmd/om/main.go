package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	mcphttp "github.com/holon-sh/mcp-bridge/http"
	"github.com/holon-sh/mcp-bridge/proxy"
	"github.com/holon-sh/om"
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
	compiled, err := om.Compile(ctx, om.OpenAPI{Data: data, Location: location})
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
		tool, err := document.Tool(call.Name)
		if err != nil || tool == nil {
			return nil, err
		}
		return tool.InputSchema.(json.RawMessage), nil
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
	chosen, err := choose(target, discover.Offers(ctx, http.DefaultTransport, target))
	if err != nil {
		return nil, nil, err
	}
	if chosen.String() != target.String() {
		fmt.Fprintln(os.Stderr, "Found", chosen)
	}
	data, at, err := discover.Get(ctx, http.DefaultTransport, chosen)
	return data, at.URL(), err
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
