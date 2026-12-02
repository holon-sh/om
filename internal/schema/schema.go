package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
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
	return unmarshal(data, math.MaxInt)
}

// maxDepth is how deeply objects and arrays may nest in a schema. The validator rebuilds the location of each subschema
// it checks against the metaschema, in metaResource, so its work grows with the cube of a schema's depth: a schema of
// 84 KB nested 4,000 levels takes it a minute. The deepest schema om compiles from GitHub's, Stripe's or Kubernetes'
// description nests 21 levels, and a GraphQL result about 3 for each field its selection nests.
const maxDepth = 128

// UnmarshalSchema is Unmarshal for a schema, which it refuses when objects and arrays nest deeper than maxDepth.
func UnmarshalSchema(data []byte) (any, error) {
	return unmarshal(data, maxDepth)
}

var (
	errOversized = errors.New("a number has too many digits or too large an exponent")
	errDeep      = fmt.Errorf("objects and arrays nest more than %d levels deep", maxDepth)
)

func unmarshal(data []byte, levels int) (any, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err == nil {
		err = refusal(value, levels)
	}
	return value, err
}

// refusal is errDeep when objects and arrays nest deeper than levels in value, and otherwise errOversized when it has a
// number Unmarshal refuses. Depth wins, so that the refusal does not depend on the order of a map's members.
func refusal(value any, levels int) error {
	var children iter.Seq[any]
	switch value := value.(type) {
	case map[string]any:
		children = maps.Values(value)
	case []any:
		children = slices.Values(value)
	case json.Number:
		_, exponent, _ := strings.Cut(strings.ToLower(string(value)), "e")
		if len(value) > 1000 || len(strings.TrimLeft(exponent, "+-0")) > 3 {
			return errOversized
		}
		return nil
	default:
		return nil
	}
	if levels == 0 {
		return errDeep
	}
	var refused error
	for child := range children {
		switch err := refusal(child, levels-1); err {
		case nil:
		case errDeep:
			return err
		default:
			refused = err
		}
	}
	return refused
}

// NewCompiler is a JSON Schema 2020-12 compiler that loads only the metaschemas embedded in it. By default it would
// open the files a schema names.
func NewCompiler() *jsonschema.Compiler {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	return compiler
}
