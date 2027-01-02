package grpc

import (
	"encoding/json"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// schemas maps messages to JSON Schema as [ProtoJSON] writes and reads them, since protojson converts every call. Each
// message a field holds is one definition, named after the message, so a recursive message needs nothing special.
//
// One definition serves arguments and results. Where the two differ it accepts both forms, so a schema is never
// tighter than what protojson writes: core refuses a result its schema rejects, and by then the call has run.
//
//   - A 64-bit integer is a string or an integer: protojson writes a string and reads both.
//   - An enum is a value's name or an integer: protojson writes the number of a value newer than the descriptors.
//   - A float is a number, or "NaN", "Infinity" or "-Infinity".
//   - No property is required: a result leaves out a field at its default, and proto3 requires none. protojson
//     refuses arguments that lack a proto2 required field.
//   - The members of a oneof are properties like any other, described as alternatives: protojson refuses two at once.
//
// [ProtoJSON]: https://protobuf.dev/programming-guides/json/
type schemas struct {
	definitions map[string]json.RawMessage
}

// special are the well-known types ProtoJSON writes in a form of their own, each with its schema.
// https://protobuf.dev/programming-guides/json/#any
var special = map[protoreflect.FullName]map[string]any{
	"google.protobuf.Timestamp":   {"type": "string", "format": "date-time"},
	"google.protobuf.Duration":    {"type": "string", "pattern": `^-?[0-9]+(\.[0-9]+)?s$`},
	"google.protobuf.FieldMask":   {"type": "string"},
	"google.protobuf.Struct":      {"type": "object"},
	"google.protobuf.Value":       {},
	"google.protobuf.ListValue":   {"type": "array"},
	"google.protobuf.Any":         {"type": "object", "properties": map[string]any{"@type": map[string]any{"type": "string"}}, "required": []string{"@type"}},
	"google.protobuf.BoolValue":   scalars[protoreflect.BoolKind],
	"google.protobuf.StringValue": scalars[protoreflect.StringKind],
	"google.protobuf.BytesValue":  scalars[protoreflect.BytesKind],
	"google.protobuf.Int32Value":  scalars[protoreflect.Int32Kind],
	"google.protobuf.UInt32Value": scalars[protoreflect.Uint32Kind],
	"google.protobuf.Int64Value":  scalars[protoreflect.Int64Kind],
	"google.protobuf.UInt64Value": scalars[protoreflect.Uint64Kind],
	"google.protobuf.FloatValue":  scalars[protoreflect.FloatKind],
	"google.protobuf.DoubleValue": scalars[protoreflect.DoubleKind],
}

var (
	integer = map[string]any{"type": "integer"}
	long    = map[string]any{"type": []string{"string", "integer"}}
	float   = map[string]any{"anyOf": []any{map[string]any{"type": "number"}, map[string]any{"enum": []string{"NaN", "Infinity", "-Infinity"}}}}
	scalars = map[protoreflect.Kind]map[string]any{
		protoreflect.BoolKind:   {"type": "boolean"},
		protoreflect.StringKind: {"type": "string"},
		protoreflect.BytesKind:  {"type": "string", "contentEncoding": "base64"},
		protoreflect.Int32Kind:  integer, protoreflect.Sint32Kind: integer, protoreflect.Sfixed32Kind: integer,
		protoreflect.Uint32Kind: integer, protoreflect.Fixed32Kind: integer,
		protoreflect.Int64Kind: long, protoreflect.Sint64Kind: long, protoreflect.Sfixed64Kind: long,
		protoreflect.Uint64Kind: long, protoreflect.Fixed64Kind: long,
		protoreflect.FloatKind: float, protoreflect.DoubleKind: float,
	}
)

// object reports whether ProtoJSON writes message as a JSON object, as it writes every message but some well-known
// types.
func object(message protoreflect.MessageDescriptor) bool {
	schema, known := special[message.FullName()]
	return !known || schema["type"] == "object"
}

// root is the schema of a tool's arguments or result: message's own schema, whose type is "object", as MCP requires
// of both. It is only for a message that is an [object].
func (s schemas) root(message protoreflect.MessageDescriptor) json.RawMessage {
	schema, known := special[message.FullName()]
	if !known {
		schema = s.fields(message)
	}
	// A schema is maps, slices and strings, which always encode.
	data, _ := json.Marshal(schema)
	return data
}

// fields is the object schema of message: a property for each field, under the name protojson writes.
func (s schemas) fields(message protoreflect.MessageDescriptor) map[string]any {
	properties := map[string]any{}
	for i := range message.Fields().Len() {
		field := message.Fields().Get(i)
		schema := s.field(field)
		description := comment(field)
		if oneof := field.ContainingOneof(); oneof != nil && !oneof.IsSynthetic() {
			names := make([]string, oneof.Fields().Len())
			for j := range names {
				names[j] = oneof.Fields().Get(j).JSONName()
			}
			description = strings.TrimSpace(description + "\n\nSet at most one of " + strings.Join(names, ", ") + ".")
		}
		if description != "" {
			// A description beside a reference applies to this property alone.
			schema = map[string]any{"description": description, "allOf": []any{schema}}
		}
		properties[field.JSONName()] = schema
	}
	object := map[string]any{"type": "object", "properties": properties}
	if description := comment(message); description != "" {
		object["description"] = description
	}
	return object
}

func (s schemas) field(field protoreflect.FieldDescriptor) map[string]any {
	switch {
	case field.IsMap():
		return map[string]any{"type": "object", "additionalProperties": s.value(field.MapValue())}
	case field.IsList():
		return map[string]any{"type": "array", "items": s.value(field)}
	}
	return s.value(field)
}

// value is the schema of one value of field: a scalar's, an enum's, or a reference to the definition of its message,
// which value adds when it is new.
func (s schemas) value(field protoreflect.FieldDescriptor) map[string]any {
	switch field.Kind() {
	case protoreflect.EnumKind:
		if field.Enum().FullName() == "google.protobuf.NullValue" {
			return map[string]any{"type": "null"}
		}
		names := make([]string, field.Enum().Values().Len())
		for i := range names {
			names[i] = string(field.Enum().Values().Get(i).Name())
		}
		return map[string]any{"anyOf": []any{map[string]any{"enum": names}, integer}}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		message := field.Message()
		if schema, known := special[message.FullName()]; known {
			return schema
		}
		name := string(message.FullName())
		if _, defined := s.definitions[name]; !defined {
			// The name is taken before the message's fields are read, so a message that holds itself ends here.
			s.definitions[name] = nil
			s.definitions[name], _ = json.Marshal(s.fields(message))
		}
		return map[string]any{"$ref": "#/$defs/" + name}
	}
	return scalars[field.Kind()]
}
