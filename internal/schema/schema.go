package schema

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

var (
	errOversizedNumber = errors.New("a number has too many digits or too large an exponent")
	unmarshalOptions   = jsonv2.JoinOptions(
		jsontext.AllowDuplicateNames(true),
		jsonv2.WithUnmarshalers(jsonv2.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst *any) error {
			if dec.PeekKind() != '0' {
				return errors.ErrUnsupported
			}
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			num := json.Number(tok.String())
			if oversizedNumber(num) {
				return errOversizedNumber
			}
			*dst = num
			return nil
		})),
	)
)

// Unmarshal decodes JSON for the validator, keeping every digit of its numbers. It refuses a number of more than 1000
// characters or with an exponent of more than three digits. [RFC 8259] allows such limits, and the shortest form of
// every float64 is within these. The validator makes a big.Rat of each number, which takes milliseconds near an
// exponent of a million and fails past it, and then the validator panics:
// https://github.com/santhosh-tekuri/jsonschema/issues/275.
//
// [RFC 8259]: https://www.rfc-editor.org/rfc/rfc8259#section-6
func Unmarshal(data []byte) (any, error) {
	var value any
	if err := jsonv2.Unmarshal(data, &value, unmarshalOptions); err != nil {
		return nil, err
	}
	return value, nil
}

func oversizedNumber(value json.Number) bool {
	if len(value) > 1000 {
		return true
	}
	if i := strings.IndexAny(string(value), "eE"); i >= 0 {
		return len(strings.TrimLeft(string(value[i+1:]), "+-0")) > 3
	}
	return false
}

type ecmaRegexp regexp2.Regexp

func (r *ecmaRegexp) MatchString(s string) bool {
	matched, err := (*regexp2.Regexp)(r).MatchString(s)
	return err == nil && matched
}

func (r *ecmaRegexp) String() string { return (*regexp2.Regexp)(r).String() }

// compileRegexp compiles patterns with the [ECMA-262] dialect that [JSON Schema 2020-12 §6.4] specifies, bounded by
// MatchTimeout so a backtracking pattern cannot stall validation.
//
// [ECMA-262]: https://262.ecma-international.org/
// [JSON Schema 2020-12 §6.4]: https://json-schema.org/draft/2020-12/json-schema-core#section-6.4
func compileRegexp(pattern string) (jsonschema.Regexp, error) {
	re, err := regexp2.Compile(pattern, regexp2.ECMAScript)
	if err != nil {
		return nil, err
	}
	re.MatchTimeout = 50 * time.Millisecond
	return (*ecmaRegexp)(re), nil
}

// NewCompiler is a JSON Schema 2020-12 compiler that loads only the metaschemas embedded in it. By default it would
// open the files a schema names.
func NewCompiler() *jsonschema.Compiler {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	compiler.UseRegexpEngine(compileRegexp)
	return compiler
}
