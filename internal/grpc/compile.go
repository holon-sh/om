package grpc

import (
	"encoding/json"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

type Source struct {
	Endpoint string
	// Descriptors is a serialized FileDescriptorSet that holds every file it imports.
	Descriptors []byte
	Security    core.Security
	Needs       []core.Need
}

// Draft compiles source: one candidate per unary method of every service in the descriptors, in the order the
// descriptors hold them, so one set always compiles to one model. It fails as a whole when the endpoint is not an API
// server om sends to or the descriptors do not load. A method om cannot serve is omitted with the reason [unserved]
// gives; core.Finish then omits one whose name is longer than an MCP tool name allows.
//
// A tool is named Service_Method. A service whose name more than one package declares, as orders.v1 and orders.v2
// both declare Orders, is named with its package too, its dots as underscores: orders_v2_Orders_GetOrder.
//
// The draft's title is the endpoint's host. Its version and description are empty: descriptors declare neither. It
// shares the descriptors as given, byte for byte, so the model's bytes do not depend on how protobuf marshals.
func Draft(source Source) (core.Draft, error) {
	server, err := core.Endpoint("gRPC", source.Endpoint)
	if err != nil {
		return core.Draft{}, err
	}
	given, files, err := load(source.Descriptors)
	if err != nil {
		return core.Draft{}, err
	}
	var services []protoreflect.ServiceDescriptor
	declared := map[protoreflect.Name]int{}
	for _, file := range given {
		// load resolved every file, so each is found.
		found, _ := files.FindFileByPath(file.GetName())
		for i := range found.Services().Len() {
			services = append(services, found.Services().Get(i))
			declared[found.Services().Get(i).Name()]++
		}
	}
	draft := core.Draft{
		Title: server.Host, Server: server.String(), Inputs: source.Needs, Definitions: map[string]json.RawMessage{},
		Shared: source.Descriptors,
	}
	schemas, types := schemas{draft.Definitions}, dynamicpb.NewTypes(files)
	for _, service := range services {
		prefix := string(service.Name()) + "_"
		if declared[service.Name()] > 1 && service.ParentFile().Package() != "" {
			prefix = strings.ReplaceAll(string(service.ParentFile().Package()), ".", "_") + "_" + prefix
		}
		for i := range service.Methods().Len() {
			method := service.Methods().Get(i)
			where := string(method.FullName())
			if reason := unserved(method); reason != "" {
				draft.Omitted = append(draft.Omitted, core.Omission{Operation: where, Reason: reason})
				continue
			}
			tool := core.Tool{Name: prefix + string(method.Name()), Description: comment(method), InputSchema: schemas.root(method.Input())}
			if object(method.Output()) {
				tool.OutputSchema = schemas.root(method.Output())
			}
			draft.Candidates = append(draft.Candidates, core.Candidate[core.Operation]{
				Value: Operation{Tool: tool, Method: where, Security: source.Security, method: method, types: types},
				Needs: source.Needs, Where: where,
			})
		}
	}
	return draft, nil
}

// unserved is why om serves no tool for method, or empty when it does. One tool call carries one request and one
// reply, so a streaming method is not served. A tool's arguments are a JSON object, so neither is a method whose
// request is not one in ProtoJSON, such as a Timestamp.
func unserved(method protoreflect.MethodDescriptor) string {
	switch {
	case method.IsStreamingClient() || method.IsStreamingServer():
		return "streaming methods are not served"
	case !object(method.Input()):
		return "its request, " + string(method.Input().FullName()) + ", is not a JSON object"
	}
	return ""
}

// comment is the comment above d in its source, when the descriptors were built with source info.
func comment(d protoreflect.Descriptor) string {
	return strings.TrimSpace(d.ParentFile().SourceLocations().ByDescriptor(d).LeadingComments)
}
