package rest

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/holon-sh/om/internal/core"
)

var (
	Placeholder  = regexp.MustCompile(`\{([^{}]+)\}`)
	toolNameChar = regexp.MustCompile(`[^A-Za-z0-9_.-]|^[.-]|[.-]$`)
	argumentChar = regexp.MustCompile(`[^A-Za-z0-9_.-]`)
)

// ResolveServer turns raw into a URL template whose variables are inputs named OM_<VARIABLE>, looked up through lookup.
// A URL that begins with a variable and that its defaults make absolute is left for [core.Upstream] to check on each
// call: digits stand for each variable while the URL is parsed, because a variable may be its port.
func ResolveServer(raw string, lookup func(string) (core.Input, bool), location *url.URL) (string, []core.Need, error) {
	var inputs []core.Need
	var names, withMarkers, withDefaults, withInputs []string
	for _, match := range Placeholder.FindAllStringSubmatch(raw, -1) {
		name := match[1]
		if slices.Contains(names, name) {
			continue
		}
		input, ok := lookup(name)
		if !ok || input.Default == nil {
			return "", nil, fmt.Errorf("server URL variable %q is undeclared", name)
		}
		input.Name = core.EnvName(name)
		inputs = append(inputs, core.Need{Input: input, Source: "server variable " + name})
		marker := fmt.Sprintf("9%018o", len(names))
		names = append(names, name)
		withMarkers = append(withMarkers, match[0], marker)
		withDefaults = append(withDefaults, marker, *input.Default)
		withInputs = append(withInputs, marker, "{"+input.Name+"}")
	}
	defaults, named := strings.NewReplacer(withDefaults...), strings.NewReplacer(withInputs...)
	template := strings.NewReplacer(withMarkers...).Replace(raw)
	if byDefault, err := url.Parse(defaults.Replace(template)); strings.HasPrefix(raw, "{") && err == nil && byDefault.IsAbs() {
		return named.Replace(template), inputs, nil
	}
	address, err := url.Parse(template)
	if err != nil {
		return "", nil, errors.New("invalid OpenAPI server URL")
	}
	if location != nil {
		address = location.ResolveReference(address)
	}
	address.Host = strings.ToLower(address.Host)
	if err := core.CheckServer(address, defaults.Replace(address.Hostname()), defaults.Replace(address.Port())); err != nil {
		return "", nil, fmt.Errorf("OpenAPI server %w", err)
	}
	return named.Replace(address.String()), inputs, nil
}

// Args builds the JSON Schema object for an HTTP operation's tool arguments, rejecting duplicate names.
type Args struct {
	properties map[string]any
	required   []string
}

// Parameter adds the argument that carries the parameter name, sent in style: name with each character model APIs
// refuse in a tool's property name as "_", within 64 bytes, and "_" for an empty name.
func (a *Args) Parameter(name string, style Style, shape any, description string, required bool) (Parameter, error) {
	argument := cmp.Or(argumentChar.ReplaceAllString(name, "_"), "_")
	argument = argument[:min(len(argument), 64)]
	parameter := Parameter{Name: name, Style: style}
	if argument != name {
		parameter.Argument = argument
	}
	return parameter, a.Add(argument, shape, description, required)
}

func (a *Args) Add(name string, shape any, description string, required bool) error {
	if a.properties == nil {
		a.properties = map[string]any{}
	}
	if _, taken := a.properties[name]; taken {
		return fmt.Errorf("more than one parameter or request body maps to the tool argument %q", name)
	}
	if fields, ok := shape.(map[string]any); ok && description != "" {
		fields["description"] = description
	}
	a.properties[name] = shape
	if required {
		a.required = append(a.required, name)
	}
	return nil
}

func (a *Args) Marshal() (json.RawMessage, error) {
	properties := a.properties
	if properties == nil {
		properties = map[string]any{}
	}
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(a.required) != 0 {
		schema["required"] = a.required
	}
	return json.Marshal(schema)
}

// ToolName formats an MCP tool name: https://github.com/modelcontextprotocol/modelcontextprotocol/issues/986
func ToolName(name, method, path string) string {
	if name == "" {
		name = strings.ToLower(method) + "_" + strings.TrimPrefix(path, "/")
	}
	name = toolNameChar.ReplaceAllString(name[:min(len(name), 128)], "_")
	if slices.Contains([]string{
		"constructor", "__defineGetter__", "__defineSetter__", "hasOwnProperty", "__lookupGetter__",
		"__lookupSetter__", "isPrototypeOf", "propertyIsEnumerable", "toString", "valueOf", "__proto__", "toLocaleString",
	}, name) {
		name = "_" + name
	}
	return name
}

// ValidMethod reports whether method is an HTTP method om sends.
func ValidMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete, http.MethodPost, http.MethodPatch, "QUERY":
		return true
	}
	return false
}

// IgnoreHeader reports whether a header parameter is managed by om itself rather than exposed as a tool argument.
// It is distinct from [core.SendableHeader], which allows Authorization for APIKeyHeader credentials.
func IgnoreHeader(name string, ignored ...string) bool {
	return slices.Contains(append([]string{"accept", "content-type", "authorization"}, ignored...), strings.ToLower(name))
}

func secret(name, suffix string) core.Need {
	return core.Need{
		Input:  core.Input{Name: core.EnvName(name) + suffix},
		Source: "security scheme " + name + strings.ReplaceAll(suffix, "_", " "),
	}
}

// Bearer returns an HTTP bearer credential and its input for security scheme name.
func Bearer(name string) (core.Credential, []core.Need) {
	token := secret(name, "")
	return core.Bearer{Input: token.Name}, []core.Need{token}
}

// Basic returns an HTTP basic credential and its username/password inputs for security scheme name.
func Basic(name string) (core.Credential, []core.Need) {
	user, password := secret(name, "_USERNAME"), secret(name, "_PASSWORD")
	return core.Basic{Username: user.Name, Password: password.Name}, []core.Need{user, password}
}

// APIKey returns an API key credential and its input for security scheme name, or nil when in/key cannot be sent.
func APIKey(name, in, key string) (core.Credential, []core.Need) {
	switch in {
	case "header":
		if !core.SendableHeader(key) {
			return nil, nil
		}
	case "query":
	case "cookie":
		if !core.CookieName(key) {
			return nil, nil
		}
	default:
		return nil, nil
	}
	need := secret(name, "")
	return core.APIKey{In: core.Location(in), Name: key, Input: need.Name}, []core.Need{need}
}

// Kind identifies an HTTP description format recognized by om.
type Kind string

const (
	KindOpenAPI        Kind = "openapi"
	KindSwagger        Kind = "swagger"
	KindOpenCollection Kind = "opencollection"
)

var (
	yamlKey   = regexp.MustCompile(`^["']?[A-Za-z0-9_.-]+["']?\s*:`)
	yamlEntry = regexp.MustCompile(`(?m)^["']?(openapi|swagger|opencollection)["']?\s*:\s*(?:"([^"\r\n]*)"|'([^'\r\n]*)'|([^#\s\r\n]+))`)
)

// Sniff reports which HTTP description format data starts, inspecting only top-level keys of JSON or YAML so it works
// on truncated prefixes (such as discover's 64 KiB read) and regardless of key order, without parsing the full document.
func Sniff(data []byte) Kind {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	for len(data) > 0 {
		line, after, _ := bytes.Cut(data, []byte("\n"))
		s := bytes.TrimSpace(line)
		if len(s) == 0 || s[0] == '#' || s[0] == '%' || bytes.Equal(s, []byte("---")) {
			data = after
			continue
		}
		if s[0] == '{' {
			return sniffJSON(bytes.TrimLeft(data, " \t\r"))
		}
		if !yamlKey.Match(data) {
			return ""
		}
		for _, sep := range []string{"\n---", "\n..."} {
			if end := bytes.Index(data, []byte(sep)); end >= 0 {
				data = data[:end]
			}
		}
		for _, m := range yamlEntry.FindAllSubmatch(data, -1) {
			quoted := len(m[2]) != 0 || len(m[3]) != 0
			if kind := versionKind(string(m[1]), cmp.Or(string(m[2]), string(m[3]), string(m[4])), quoted); kind != "" {
				return kind
			}
		}
		return ""
	}
	return ""
}

func sniffJSON(data []byte) Kind {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return ""
	}
	for dec.PeekKind() != '}' {
		key, err := dec.ReadToken()
		if err != nil || key.Kind() != '"' {
			return ""
		}
		if name := key.String(); (name == "openapi" || name == "swagger" || name == "opencollection") && dec.PeekKind() == '"' {
			val, err := dec.ReadToken()
			if err != nil {
				return ""
			}
			if kind := versionKind(name, val.String(), true); kind != "" {
				return kind
			}
		} else if err := dec.SkipValue(); err != nil {
			return ""
		}
	}
	return ""
}

func versionKind(field, value string, quoted bool) Kind {
	switch {
	case field == "openapi" && strings.HasPrefix(value, "3."):
		return KindOpenAPI
	case field == "swagger" && quoted && value == "2.0":
		return KindSwagger
	case field == "opencollection" && strings.HasPrefix(value, "1."):
		return KindOpenCollection
	}
	return ""
}
