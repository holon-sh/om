package schema

import (
	"bytes"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type Compiler map[string]*jsonschema.Schema

func (c Compiler) Compile(schema []byte) (*jsonschema.Schema, error) {
	if compiled, ok := c[string(schema)]; ok {
		return compiled, nil
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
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
