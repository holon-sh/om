package openapi

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/internal/core"
)

var placeholder = regexp.MustCompile(`\{([^{}]+)\}`)

// resolveServer is the document's first server as a URL template whose variables are inputs named OM_<VARIABLE>, each
// with the document's default, and those inputs.
func resolveServer(servers openapi3.Servers, location *url.URL) (string, []core.Need, error) {
	server := &openapi3.Server{URL: "/"}
	if len(servers) != 0 {
		server = servers[0]
	}
	var inputs []core.Need
	var names []string
	var withMarkers, withDefaults, withInputs []string
	for _, match := range placeholder.FindAllStringSubmatch(server.URL, -1) {
		name := match[1]
		if slices.Contains(names, name) {
			continue
		}
		declared := server.Variables[name]
		if declared == nil {
			return "", nil, fmt.Errorf("server URL variable %q is undeclared", name)
		}
		variable := core.Need{
			Input:  core.Input{Name: core.EnvName(name), Default: &declared.Default, Choices: declared.Enum},
			Source: "server variable " + name,
		}
		inputs = append(inputs, variable)
		marker := fmt.Sprintf("om-variable-%d", len(names))
		names = append(names, name)
		withMarkers = append(withMarkers, match[0], marker)
		withDefaults = append(withDefaults, marker, declared.Default)
		withInputs = append(withInputs, marker, "{"+variable.Name+"}")
	}
	address, err := url.Parse(strings.NewReplacer(withMarkers...).Replace(server.URL))
	if err != nil {
		return "", nil, errors.New("invalid OpenAPI server URL")
	}
	if location != nil {
		address = location.ResolveReference(address)
	}
	address.Host = strings.ToLower(address.Host)
	if err := core.CheckServer(address, strings.NewReplacer(withDefaults...).Replace(address.Hostname())); err != nil {
		return "", nil, fmt.Errorf("OpenAPI server %w", err)
	}
	return strings.NewReplacer(withInputs...).Replace(address.String()), inputs, nil
}
