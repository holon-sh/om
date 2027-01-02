//go:build !wasip1

package om

import (
	"context"
	"encoding/json"

	"github.com/holon-sh/om/internal/core"
	"github.com/holon-sh/om/internal/grpc"
)

// GRPC is a gRPC API and the descriptors that describe it: each unary method of each service becomes one tool, named
// Service_Method, whose input is the method's request and whose result is its response, both as [ProtoJSON]. A service
// whose name two packages declare is named with its package too: orders_v2_Orders_GetOrder. A streaming method is
// left out, as one tool call carries one request and one reply. Descriptors name neither the API's address nor how it
// authenticates, so GRPC carries both, as [GraphQL] does.
//
// om calls a method as [gRPC over HTTP/2] through the transport the host gives [Document.Handler], which must
// negotiate HTTP/2, as [http.DefaultTransport] does. The WebAssembly bindings do not serve gRPC: GRPC is not built
// for them, and they refuse a gRPC model as one of a protocol they do not serve.
//
// [ProtoJSON]: https://protobuf.dev/programming-guides/json/
// [gRPC over HTTP/2]: https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md
type GRPC struct {
	// Endpoint is the URL of the server om calls every method at: https, with a host, and without credentials, a
	// query or a fragment. It is the Document's server.
	Endpoint string
	// Descriptors is a serialized [FileDescriptorSet] that holds the API's files and every file they import, as
	// "buf build -o api.binpb" or "protoc --include_imports --include_source_info -o api.binpb" writes it. With
	// source info, a comment above a method, message or field is its description. The Document stores the set as
	// given, so build it for the services to serve.
	//
	// [FileDescriptorSet]: https://protobuf.dev/programming-guides/techniques/#self-description
	Descriptors []byte
	// Credential is what every call sends to authenticate, as gRPC metadata, which is HTTP headers. It is nil for an
	// API that needs none. Mutual TLS is the transport's.
	Credential Credential
}

var gRPC = protocol{key: "grpc", name: "gRPC", version: grpc.Format, oldest: grpc.Format, decode: grpc.Decode,
	decodeEvents: func(json.RawMessage) ([]core.Subscription, error) { return nil, nil },
	servers:      func(*core.Catalog) []string { return nil }, written: func(*core.Catalog) int { return grpc.Format }}

func init() { protocols = append(protocols, gRPC) }

func (g GRPC) draft(context.Context) (core.Draft, protocol, error) {
	security, needs, err := securityOf(g.Credential)
	if err != nil {
		return core.Draft{}, gRPC, err
	}
	draft, err := grpc.Draft(grpc.Source{Endpoint: g.Endpoint, Descriptors: g.Descriptors, Security: security, Needs: needs})
	return draft, gRPC, err
}
