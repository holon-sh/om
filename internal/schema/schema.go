package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Unmarshal decodes JSON for the validator, keeping every digit of its numbers. It refuses a number of more than 1000
// characters or with an exponent of more than three digits. [RFC 8259] allows such limits, and the shortest form of
// every float64 is within these. The validator makes a big.Rat of each number, which takes milliseconds near an
// exponent of a million and fails past it, and then the validator panics:
// https://github.com/santhosh-tekuri/jsonschema/issues/275.
//
// [RFC 8259]: https://www.rfc-editor.org/rfc/rfc8259#section-6
func Unmarshal(data []byte) (any, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err == nil && oversized(value) {
		err = errors.New("a number has too many digits or too large an exponent")
	}
	return value, err
}

func oversized(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		return slices.ContainsFunc(slices.Collect(maps.Values(value)), oversized)
	case []any:
		return slices.ContainsFunc(value, oversized)
	case json.Number:
		_, exponent, _ := strings.Cut(strings.ToLower(string(value)), "e")
		return len(value) > 1000 || len(strings.TrimLeft(exponent, "+-0")) > 3
	}
	return false
}

type Compiler map[string]*jsonschema.Schema

func (c Compiler) Compile(schema []byte) (*jsonschema.Schema, error) {
	if compiled, ok := c[string(schema)]; ok {
		return compiled, nil
	}
	document, err := Unmarshal(schema)
	if err != nil {
		return nil, err
	}
	compiler := NewCompiler()
	const location = "urn:om:schema"
	if err := compiler.AddResource(location, document); err != nil {
		return nil, err
	}
	compiled, err := compiler.Compile(location)
	if err != nil {
		return nil, err
	}
	c[string(schema)] = compiled
	return compiled, nil
}

// NewCompiler is a JSON Schema 2020-12 compiler that loads only the metaschemas embedded in it. By default it would
// open the files a schema names.
func NewCompiler() *jsonschema.Compiler {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	return compiler
}
