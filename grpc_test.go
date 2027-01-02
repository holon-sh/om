//go:build !wasip1

package om_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/om"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// orders is the FileDescriptorSet of a gRPC API whose Order holds a field of every kind the schema mapping treats
// differently, and whose two packages both declare a service named Orders.
func orders(t *testing.T) []byte {
	t.Helper()
	type kind = descriptorpb.FieldDescriptorProto_Type
	field := func(name string, number int32, kind kind, typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{Name: &name, Number: &number, Type: kind.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		if typeName != "" {
			f.TypeName = &typeName
		}
		return f
	}
	repeated := func(f *descriptorpb.FieldDescriptorProto) *descriptorpb.FieldDescriptorProto {
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		return f
	}
	choice := func(f *descriptorpb.FieldDescriptorProto) *descriptorpb.FieldDescriptorProto {
		f.OneofIndex = proto.Int32(0)
		return f
	}
	method := func(name, input, output string, streams bool) *descriptorpb.MethodDescriptorProto {
		return &descriptorpb.MethodDescriptorProto{Name: &name, InputType: &input, OutputType: &output, ServerStreaming: &streams}
	}
	const (
		text    = descriptorpb.FieldDescriptorProto_TYPE_STRING
		message = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
		order   = ".orders.v1.Order"
	)
	v1 := &descriptorpb.FileDescriptorProto{
		Name: proto.String("orders/v1/orders.proto"), Package: proto.String("orders.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{"google/protobuf/any.proto", "google/protobuf/duration.proto", "google/protobuf/field_mask.proto",
			"google/protobuf/struct.proto", "google/protobuf/timestamp.proto", "google/protobuf/wrappers.proto"},
		EnumType: []*descriptorpb.EnumDescriptorProto{{Name: proto.String("Status"), Value: []*descriptorpb.EnumValueDescriptorProto{
			{Name: proto.String("STATUS_UNSPECIFIED"), Number: proto.Int32(0)}, {Name: proto.String("PAID"), Number: proto.Int32(1)},
		}}},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("Order"),
			Field: []*descriptorpb.FieldDescriptorProto{
				field("id", 1, text, ""),
				field("total_cents", 2, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
				field("count", 3, descriptorpb.FieldDescriptorProto_TYPE_UINT64, ""),
				field("quantity", 4, descriptorpb.FieldDescriptorProto_TYPE_INT32, ""),
				field("ratio", 5, descriptorpb.FieldDescriptorProto_TYPE_DOUBLE, ""),
				field("blob", 6, descriptorpb.FieldDescriptorProto_TYPE_BYTES, ""),
				field("status", 7, descriptorpb.FieldDescriptorProto_TYPE_ENUM, ".orders.v1.Status"),
				repeated(field("children", 8, message, order)),
				repeated(field("by_name", 9, message, ".orders.v1.Order.ByNameEntry")),
				choice(field("card", 10, text, "")),
				choice(field("iban", 11, text, "")),
				field("created", 12, message, ".google.protobuf.Timestamp"),
				field("ttl", 13, message, ".google.protobuf.Duration"),
				field("detail", 14, message, ".google.protobuf.Any"),
				field("extra", 15, message, ".google.protobuf.Struct"),
				field("maybe", 16, message, ".google.protobuf.Int64Value"),
				field("mask", 17, message, ".google.protobuf.FieldMask"),
				field("anything", 18, message, ".google.protobuf.Value"),
				field("paid", 19, descriptorpb.FieldDescriptorProto_TYPE_BOOL, ""),
			},
			OneofDecl: []*descriptorpb.OneofDescriptorProto{{Name: proto.String("payment")}},
			NestedType: []*descriptorpb.DescriptorProto{{
				Name:    proto.String("ByNameEntry"),
				Field:   []*descriptorpb.FieldDescriptorProto{field("key", 1, text, ""), field("value", 2, message, order)},
				Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
			}},
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: proto.String("Orders"), Method: []*descriptorpb.MethodDescriptorProto{
			method("Echo", order, order, false),
			method("Watch", order, order, true),
			method("At", ".google.protobuf.Timestamp", order, false),
			method("Now", order, ".google.protobuf.Timestamp", false),
		}}},
		// The comment above Orders.Echo: service 0 (field 6), method 0 (field 2).
		SourceCodeInfo: &descriptorpb.SourceCodeInfo{Location: []*descriptorpb.SourceCodeInfo_Location{
			{Path: []int32{6, 0, 2, 0}, Span: []int32{0, 0, 0}, LeadingComments: proto.String(" Returns the order it is sent.\n")},
		}},
	}
	v2 := &descriptorpb.FileDescriptorProto{
		Name: proto.String("orders/v2/orders.proto"), Package: proto.String("orders.v2"), Syntax: proto.String("proto3"),
		Dependency: []string{"orders/v1/orders.proto"},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: proto.String("Orders"), Method: []*descriptorpb.MethodDescriptorProto{
			method("Echo", order, order, false),
		}}},
	}
	set := &descriptorpb.FileDescriptorSet{}
	for _, imported := range []protoreflect.FileDescriptor{
		anypb.File_google_protobuf_any_proto, durationpb.File_google_protobuf_duration_proto, fieldmaskpb.File_google_protobuf_field_mask_proto,
		structpb.File_google_protobuf_struct_proto, timestamppb.File_google_protobuf_timestamp_proto, wrapperspb.File_google_protobuf_wrappers_proto,
	} {
		set.File = append(set.File, protodesc.ToFileDescriptorProto(imported))
	}
	set.File = append(set.File, v1, v2)
	data, err := proto.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// grpcServer answers gRPC over HTTP/2 as a server does: a length-prefixed reply and the status in trailers, or, for a
// call it fails before replying, the status in headers. reply is the message and status for one request.
func grpcServer(t *testing.T, reply func(r *http.Request, request []byte) (message []byte, status, text string)) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.ProtoMajor != 2 || r.Header.Get("Content-Type") != "application/grpc" || r.Header.Get("Te") != "trailers" ||
			len(body) < 5 || body[0] != 0 || int(binary.BigEndian.Uint32(body[1:5])) != len(body)-5 {
			http.Error(w, "not a gRPC request", http.StatusUnsupportedMediaType)
			return
		}
		message, status, text := reply(r, body[5:])
		w.Header().Set("Content-Type", "application/grpc")
		if message == nil {
			w.Header().Set("Grpc-Status", status)
			w.Header().Set("Grpc-Message", text)
			return
		}
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		_, _ = w.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...))
		if status != "" {
			w.Header().Set("Grpc-Status", status)
			w.Header().Set("Grpc-Message", text)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func TestGRPC(t *testing.T) {
	descriptors := orders(t)
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(descriptors, &set); err != nil {
		t.Fatal(err)
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		t.Fatal(err)
	}
	found, _ := files.FindDescriptorByName("orders.v1.Order")
	order := found.(protoreflect.MessageDescriptor)
	types := dynamicpb.NewTypes(files)

	var calls []string
	server := grpcServer(t, func(r *http.Request, request []byte) ([]byte, string, string) {
		calls = append(calls, r.URL.Path+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Grpc-Timeout"))
		received := dynamicpb.NewMessage(order)
		if err := proto.Unmarshal(request, received); err != nil {
			return nil, "13", err.Error()
		}
		switch received.Get(order.Fields().ByName("id")).String() {
		case "missing":
			return nil, "5", "no such order%3A missing"
		case "late":
			return request, "4", "too slow"
		case "silent":
			return request, "", ""
		case "newer":
			// A server built from newer descriptors: an enum number and an Any type the stored set does not know.
			received.Set(order.Fields().ByName("status"), protoreflect.ValueOfEnum(7))
		case "foreign":
			detail := received.Mutable(order.Fields().ByName("detail")).Message()
			detail.Set(detail.Descriptor().Fields().ByName("type_url"), protoreflect.ValueOfString("type.googleapis.com/orders.v9.Refund"))
		case "now":
			stamp, _ := proto.Marshal(&timestamppb.Timestamp{Seconds: 1})
			return stamp, "0", ""
		}
		message, _ := proto.Marshal(received)
		return message, "0", ""
	})

	compiled := mustCompile(t, om.GRPC{Endpoint: server.URL, Descriptors: descriptors, Credential: om.BearerToken{}})
	var omitted []string
	for _, omission := range compiled.Omitted {
		omitted = append(omitted, omission.String())
	}
	if want := []string{
		"orders.v1.Orders.Watch: streaming methods are not served",
		"orders.v1.Orders.At: its request, google.protobuf.Timestamp, is not a JSON object",
	}; !slices.Equal(omitted, want) {
		t.Fatalf("omitted %q, want %q", omitted, want)
	}
	// The stored model alone serves: it decodes with no source, and encodes to the same bytes again.
	document := roundTripDocument(t, compiled.Document, `{"grpc":1,`)
	model, _ := json.Marshal(document)
	if again, _ := json.Marshal(mustCompile(t, om.GRPC{Endpoint: server.URL, Descriptors: descriptors, Credential: om.BearerToken{}}).Document); !bytes.Equal(model, again) {
		t.Fatal("one source compiled to two models")
	}
	page, err := document.Tools("")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range page.Tools {
		names = append(names, tool.Name)
	}
	// Two packages declare Orders, so each tool is named with its package.
	if want := []string{"orders_v1_Orders_Echo", "orders_v1_Orders_Now", "orders_v2_Orders_Echo"}; !slices.Equal(names, want) {
		t.Fatalf("tools %q, want %q", names, want)
	}
	echo, err := document.Tool("orders_v1_Orders_Echo")
	if err != nil || echo.Description != "Returns the order it is sent." || echo.OutputSchema == nil {
		t.Fatalf("Echo is listed as %+v: %v", echo, err)
	}
	if now, _ := document.Tool("orders_v1_Orders_Now"); now.OutputSchema != nil {
		t.Fatal("a reply that is not a JSON object has an output schema")
	}

	caller, err := document.Caller(mapLookup(map[string]string{"OM_TOKEN": "secret"}), server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	call := func(tool, arguments string) (text string, result *mcp.CallToolResult) {
		t.Helper()
		result, err := caller.Call(t.Context(), tool, json.RawMessage(arguments))
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Content) != 0 {
			text = result.Content[0].(*mcp.TextContent).Text
		}
		return text, result
	}

	// Every kind of field goes out as protojson reads it and comes back as protojson writes it, and core checks both
	// against the schemas om mapped from the descriptors: the arguments before the call and the result after.
	for _, arguments := range []string{
		`{}`,
		`{"id":"a","totalCents":"-9007199254740993","count":18446744073709551615,"quantity":-3,"ratio":1.5,"blob":"AQID","status":"PAID","paid":true}`,
		`{"ratio":"NaN","status":1,"card":"4242"}`,
		`{"children":[{"id":"b","children":[{"id":"c"}]}],"byName":{"x":{"iban":"DE00"}}}`,
		`{"created":"2027-01-02T15:04:05.000000006Z","ttl":"3.500s","mask":"id,totalCents","maybe":"7","extra":{"a":[1,null,{"b":true}]},"anything":[1,"two"]}`,
		`{"detail":{"@type":"type.googleapis.com/orders.v1.Order","id":"inner","totalCents":"5"}}`,
		`{"detail":{"@type":"type.googleapis.com/google.protobuf.Duration","value":"1s"}}`,
	} {
		text, result := call("orders_v1_Orders_Echo", arguments)
		if result.IsError {
			t.Fatalf("%s failed: %s", arguments, text)
		}
		sent, received := dynamicpb.NewMessage(order), dynamicpb.NewMessage(order)
		options := protojson.UnmarshalOptions{Resolver: types}
		if err := options.Unmarshal([]byte(arguments), sent); err != nil {
			t.Fatal(err)
		}
		structured, _ := json.Marshal(result.StructuredContent)
		if err := options.Unmarshal(structured, received); err != nil || !proto.Equal(sent, received) {
			t.Fatalf("%s came back as %s: %v", arguments, structured, err)
		}
	}
	if want := "/orders.v1.Orders/Echo Bearer secret 30S"; calls[0] != want {
		t.Fatalf("the call went out as %q, want %q", calls[0], want)
	}

	// What a newer server sends that the stored descriptors do not describe.
	if text, result := call("orders_v1_Orders_Echo", `{"id":"newer"}`); result.IsError || !strings.Contains(text, `"status":7`) {
		t.Fatalf("an enum value newer than the descriptors came back as %s", text)
	}
	if text, result := call("orders_v1_Orders_Echo", `{"id":"foreign"}`); !result.IsError || !strings.Contains(text, "orders.v9.Refund") {
		t.Fatalf("an Any of a type the descriptors lack came back as %s", text)
	}
	if text, result := call("orders_v1_Orders_Now", `{"id":"now"}`); result.IsError || text != `"1970-01-01T00:00:01Z"` || result.StructuredContent != nil {
		t.Fatalf("a Timestamp reply came back as %s", text)
	}

	// The status reaches the agent by name, from the headers of a call that failed before it replied or from the
	// trailers, and a reply without one is not a success.
	for id, want := range map[string]string{
		"missing": "gRPC NOT_FOUND: no such order: missing",
		"late":    "gRPC DEADLINE_EXCEEDED: too slow",
		"silent":  "The gRPC API answered without a status, so the call may not have completed.",
	} {
		if text, result := call("orders_v1_Orders_Echo", `{"id":"`+id+`"}`); !result.IsError || text != want {
			t.Fatalf("%s: got %q, want %q", id, text, want)
		}
	}

	// Arguments protojson refuses never reach the API: those the schema rejects, and two members of one oneof, which it
	// cannot say.
	sent := len(calls)
	for _, arguments := range []string{`{"quantity":"many"}`, `{"card":"4242","iban":"DE00"}`, `{"detail":{"@type":"type.googleapis.com/orders.v9.Refund"}}`} {
		if text, result := call("orders_v1_Orders_Echo", arguments); !result.IsError || !strings.HasPrefix(text, "Input validation error") {
			t.Fatalf("%s was not refused as invalid: %s", arguments, text)
		}
	}
	if len(calls) != sent {
		t.Fatal("invalid arguments reached the API")
	}

	// A host whose transport speaks only HTTP/1.1 learns why nothing works.
	plain := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(plain.Close)
	document.Server = plain.URL
	old, err := document.Caller(mapLookup(map[string]string{"OM_TOKEN": "secret"}), plain.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	result, err := old.Call(t.Context(), "orders_v1_Orders_Echo", json.RawMessage(`{}`))
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "gRPC needs HTTP/2") {
		t.Fatalf("a call over HTTP/1.1 answered %+v: %v", result, err)
	}
}

// A set in which one package declares a service names its tools without the package, and a set that does not resolve
// or an endpoint om does not send to fails the compile.
func TestGRPCSource(t *testing.T) {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(orders(t), &set); err != nil {
		t.Fatal(err)
	}
	v2 := len(set.File) - 1
	alone, _ := proto.Marshal(&descriptorpb.FileDescriptorSet{File: set.File[:v2]})
	page, err := mustCompile(t, om.GRPC{Endpoint: "https://orders.test", Descriptors: alone}).Document.Tools("")
	if err != nil || len(page.Tools) != 2 || page.Tools[0].Name != "Orders_Echo" {
		t.Fatalf("one package's tools: %+v, %v", page, err)
	}
	unresolved, _ := proto.Marshal(&descriptorpb.FileDescriptorSet{File: set.File[v2:]})
	for name, source := range map[string]om.GRPC{
		"imports left out":  {Endpoint: "https://orders.test", Descriptors: unresolved},
		"no descriptors":    {Endpoint: "https://orders.test"},
		"not a descriptor":  {Endpoint: "https://orders.test", Descriptors: []byte("syntax = \"proto3\";")},
		"plaintext":         {Endpoint: "http://orders.test", Descriptors: alone},
		"unsendable header": {Endpoint: "https://orders.test", Descriptors: alone, Credential: om.APIKeyHeader{Name: "Host"}},
	} {
		if _, err := om.Compile(t.Context(), source); err == nil {
			t.Errorf("compiled a source with %s", name)
		}
	}
}
