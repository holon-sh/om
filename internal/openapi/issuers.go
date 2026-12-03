package openapi

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// discoverIssuers sets [oauth2MetadataUrl] on each OAuth 2.0 scheme in doc that lacks one, which every OpenAPI version
// before 3.2 does. A scheme's flows name its authorization server's endpoints, as [relative references] resolved against
// server. Its issuer is the origin or a parent path of an endpoint whose metadata, fetched through transport as an MCP
// client finds it ([MCP authorization server metadata discovery]), states that issuer ([RFC 8414 §3.3]) and every
// endpoint the flows name ([RFC 8414 §2]).
//
// [oauth2MetadataUrl]: https://spec.openapis.org/oas/v3.2.0.html#security-scheme-oauth2-metadata-url
// [relative references]: https://spec.openapis.org/oas/v3.2.0.html#relative-references-in-api-urls
// [MCP authorization server metadata discovery]: https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization#authorization-server-metadata-discovery
// [RFC 8414 §3.3]: https://www.rfc-editor.org/rfc/rfc8414.html#section-3.3
// [RFC 8414 §2]: https://www.rfc-editor.org/rfc/rfc8414.html#section-2
func discoverIssuers(ctx context.Context, doc *openapi3.T, server string, transport http.RoundTripper) {
	if transport == nil || doc.Components == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, core.DocumentTimeout)
	defer cancel()
	client := &http.Client{Transport: transport}
	metadata := map[string]*oauthex.AuthServerMeta{}
	schemes := doc.Components.SecuritySchemes
	for _, name := range slices.Sorted(maps.Keys(schemes)) {
		ref := schemes[name]
		if ref == nil || ref.Value == nil || ref.Value.Type != "oauth2" || ref.Value.Flows == nil || ref.Value.Extensions["oauth2MetadataUrl"] != nil {
			continue
		}
		scheme := ref.Value
		endpoints, ok := flowEndpoints(scheme.Flows, server)
		if !ok {
			continue
		}
		for _, candidate := range candidates(endpoints) {
			found, fetched := metadata[candidate]
			if !fetched {
				found, _ = auth.GetAuthServerMetadata(ctx, candidate, client)
				metadata[candidate] = found
			}
			if found == nil ||
				(endpoints.authorization != nil && endpoints.authorization.String() != found.AuthorizationEndpoint) ||
				(endpoints.token != nil && endpoints.token.String() != found.TokenEndpoint) {
				continue
			}
			if scheme.Extensions == nil {
				scheme.Extensions = map[string]any{}
			}
			// RFC 8414 §3.1 inserts /.well-known/oauth-authorization-server between host and path; issuer() inverts this
			// losslessly, including a trailing slash when the metadata states one.
			u, _ := url.Parse(found.Issuer)
			scheme.Extensions["oauth2MetadataUrl"] = u.Scheme + "://" + u.Host + "/.well-known/oauth-authorization-server" + u.EscapedPath()
			break
		}
	}
}

// endpoints are the parsed, absolute https URLs of the authorization and token endpoints a scheme's flows name.
type endpoints struct{ authorization, token *url.URL }

// flowEndpoints resolves the endpoints of flows against server, false when two flows name different ones, none names
// any, or one is relative to a templated server or not an https URL.
func flowEndpoints(flows *openapi3.OAuthFlows, server string) (endpoints, bool) {
	base, baseErr := url.Parse(server)
	var named endpoints
	agree := func(held **url.URL, raw string) bool {
		if raw == "" {
			return true
		}
		u, err := url.Parse(raw)
		if err != nil {
			return false
		}
		if !u.IsAbs() {
			if baseErr != nil || strings.Contains(server, "{") {
				return false
			}
			u = base.ResolveReference(u)
		}
		if u.Scheme != "https" || u.Host == "" || (*held != nil && (*held).String() != u.String()) {
			return false
		}
		*held = u
		return true
	}
	for _, flow := range []*openapi3.OAuthFlow{flows.Implicit, flows.Password, flows.ClientCredentials, flows.AuthorizationCode} {
		if flow != nil && (!agree(&named.authorization, flow.AuthorizationURL) || !agree(&named.token, flow.TokenURL)) {
			return endpoints{}, false
		}
	}
	return named, named != endpoints{}
}

// candidates are the issuers an endpoint may have, each endpoint's origin and then its parent paths, in order.
func candidates(named endpoints) []string {
	var issuers []string
	for _, address := range []*url.URL{named.authorization, named.token} {
		if address == nil {
			continue
		}
		issuer := address.Scheme + "://" + address.Host
		segments := strings.Split(strings.Trim(address.EscapedPath(), "/"), "/")
		for i := range len(segments) {
			if i > 0 {
				issuer += "/" + segments[i-1]
			}
			if !slices.Contains(issuers, issuer) {
				issuers = append(issuers, issuer)
			}
		}
	}
	return issuers
}
