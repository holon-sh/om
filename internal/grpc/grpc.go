// Package grpc is om's gRPC protocol: the unary methods of the services a FileDescriptorSet describes, served as one
// tool per method. Each call sends its arguments, read as [ProtoJSON], in one [gRPC over HTTP/2] message, and turns
// the reply into ProtoJSON.
//
// Only this package knows protobuf. It converts with google.golang.org/protobuf alone, driven by the descriptors a
// model stores, so serving needs no .proto file, no generated code and no live server, and om has no codec of its own.
// The call travels through the host's http.RoundTripper like every other protocol's: there is no gRPC client here.
//
// [ProtoJSON]: https://protobuf.dev/programming-guides/json/
// [gRPC over HTTP/2]: https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md
package grpc

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/holon-sh/om/internal/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Format is the version of the gRPC model this package writes and serves. A model stores it under the key "grpc".
// Raising it strands stored gRPC models only.
const Format = 1

// Operation is one unary method: the tool it is listed as and the method om calls for it.
//
// InputSchema describes the request message and OutputSchema the response message, both as ProtoJSON. A method whose
// response is not a JSON object in ProtoJSON, such as a Timestamp, has no OutputSchema, and its result is text.
type Operation struct {
	core.Tool
	// Method is the method's full name, such as "orders.v1.Orders.GetOrder", which the model's descriptors describe.
	Method   string        `json:"method"`
	Security core.Security `json:"security,omitempty"`

	method protoreflect.MethodDescriptor
	// types resolve a google.protobuf.Any and extensions in the model's descriptors, never in the process's registry,
	// which knows none of the API's messages.
	types *dynamicpb.Types
}

// load reads descriptors, a serialized FileDescriptorSet, as the files it holds, in the order it holds them.
func load(descriptors []byte) ([]*descriptorpb.FileDescriptorProto, *protoregistry.Files, error) {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(descriptors, &set); err != nil {
		return nil, nil, fmt.Errorf("the descriptors are not a FileDescriptorSet: %w", err)
	}
	if len(set.File) == 0 {
		return nil, nil, fmt.Errorf("the descriptors hold no file")
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return nil, nil, fmt.Errorf("the descriptors do not resolve, so build them with their imports: %w", err)
	}
	return set.File, files, nil
}

// Decode reads the operations of a model whose format is Format, and finds each one's method in descriptors, the
// FileDescriptorSet the model stores. It refuses an operation it could not send as stored: one whose method the
// descriptors lack, or one [unserved].
func Decode(data json.RawMessage, descriptors []byte) ([]core.Operation, error) {
	_, files, err := load(descriptors)
	if err != nil {
		return nil, err
	}
	types := dynamicpb.NewTypes(files)
	return core.Decode(data, func(o Operation) (core.Operation, error) {
		found, _ := files.FindDescriptorByName(protoreflect.FullName(o.Method))
		method, ok := found.(protoreflect.MethodDescriptor)
		if !ok {
			return nil, fmt.Errorf("gRPC operation %q: the descriptors have no method %q", o.Name, o.Method)
		}
		if reason := unserved(method); reason != "" {
			return nil, fmt.Errorf("gRPC operation %q: %s", o.Name, reason)
		}
		o.method, o.types = method, types
		return o, nil
	})
}

// Annotations are none: om reads no hint from a method, so clients treat each as possibly destructive.
func (o Operation) Annotations() *mcp.ToolAnnotations { return nil }

// timeout is core's limit on an exchange as a grpc-timeout, so the API stops working on a call om has given up on.
const timeout = "30S"

// Request is a POST of the arguments as one uncompressed length-prefixed message. protojson reads the arguments after
// core has checked them against the input schema, and refuses what that schema cannot say, such as two members of one
// oneof. om sends no grpc-accept-encoding, so the API answers uncompressed.
func (o Operation) Request(arguments json.RawMessage) (core.Request, error) {
	message := dynamicpb.NewMessage(o.method.Input())
	err := protojson.UnmarshalOptions{Resolver: o.types}.Unmarshal(arguments, message)
	var payload []byte
	if err == nil {
		payload, err = proto.Marshal(message)
	}
	if err != nil {
		return core.Request{}, core.Refusal(fmt.Sprintf("Input validation error: Invalid arguments for tool %s: %v", o.Name, err))
	}
	return core.Request{
		Method: http.MethodPost,
		Path:   "/" + string(o.method.Parent().FullName()) + "/" + string(o.method.Name()),
		Header: http.Header{"Content-Type": {"application/grpc"}, "Te": {"trailers"}, "Grpc-Timeout": {timeout}},
		Body:   append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(payload))), payload...), Security: o.Security,
	}, nil
}

// codes are the names of the [gRPC status codes], by number.
//
// [gRPC status codes]: https://github.com/grpc/grpc/blob/master/doc/statuscodes.md
var codes = []string{"OK", "CANCELLED", "UNKNOWN", "INVALID_ARGUMENT", "DEADLINE_EXCEEDED", "NOT_FOUND", "ALREADY_EXISTS",
	"PERMISSION_DENIED", "RESOURCE_EXHAUSTED", "FAILED_PRECONDITION", "ABORTED", "OUT_OF_RANGE", "UNIMPLEMENTED", "INTERNAL",
	"UNAVAILABLE", "DATA_LOSS", "UNAUTHENTICATED"}

// Result turns the response into what the agent receives.
//
//   - An answer that is not gRPC is an error result: one over HTTP/1.1 says so, since gRPC needs HTTP/2 from om to the
//     API, and any other names the HTTP status and body, as an OpenAPI operation's failure does.
//   - A status other than OK is an error result naming it and its message: "gRPC NOT_FOUND: no such order". The status
//     is in the trailers, or in the headers when the API failed before it sent a message. An answer with no status is
//     an error result too, since the call may not have completed.
//   - An OK answer is the reply as ProtoJSON, which core checks against the output schema.
func (o Operation) Result(response core.Response) (core.Outcome, error) {
	field := func(name string) string { return cmp.Or(response.Trailer.Get(name), response.Header.Get(name)) }
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch {
	case mediaType != "application/grpc" && !strings.HasPrefix(mediaType, "application/grpc+"):
		if response.ProtoMajor < 2 {
			return core.Outcome{}, core.Refusal(fmt.Sprintf("The gRPC API was reached over HTTP/1.1 and answered HTTP %d. gRPC needs HTTP/2 from om to the API.", response.Status))
		}
		return core.Outcome{}, response.Refusal()
	case field("Grpc-Status") == "":
		return core.Outcome{}, core.Refusal("The gRPC API answered without a status, so the call may not have completed.")
	case field("Grpc-Status") != "0":
		name := field("Grpc-Status")
		if code, err := strconv.Atoi(name); err == nil && code > 0 && code < len(codes) {
			name = codes[code]
		}
		// https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md#responses percent-encodes the message.
		if message, err := url.PathUnescape(field("Grpc-Message")); err == nil && message != "" {
			return core.Outcome{}, core.Refusal("gRPC " + name + ": " + message)
		}
		return core.Outcome{}, core.Refusal("gRPC " + name)
	}
	body := []byte(response.Body)
	if len(body) < 5 || body[0] != 0 || uint64(binary.BigEndian.Uint32(body[1:5])) != uint64(len(body)-5) {
		return core.Outcome{}, core.Refusal("The gRPC API did not answer with one uncompressed message.")
	}
	message := dynamicpb.NewMessage(o.method.Output())
	if err := proto.Unmarshal(body[5:], message); err != nil {
		return core.Outcome{}, core.Refusal("The gRPC API's reply is not the message its descriptors describe.")
	}
	// The one reply protojson cannot write is an Any of a type the descriptors lack.
	text, err := protojson.MarshalOptions{Resolver: o.types}.Marshal(message)
	if err != nil {
		return core.Outcome{}, core.Refusal(fmt.Sprintf("The gRPC API's reply cannot be shown as JSON: %v", err))
	}
	// protojson varies its white space so that nothing depends on its bytes.
	var compact bytes.Buffer
	if err := json.Compact(&compact, text); err != nil {
		return core.Outcome{}, err
	}
	if o.OutputSchema == nil {
		return core.Outcome{Text: compact.String()}, nil
	}
	return core.Outcome{Text: compact.String(), Structured: compact.Bytes()}, nil
}
