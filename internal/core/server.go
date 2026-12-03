package core

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	Placeholder = regexp.MustCompile(`\{([^{}]+)\}`)
	dnsLabel    = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

func ResolveServer(kind, raw string, lookup func(string) (Input, bool), location *url.URL) (string, []Need, error) {
	var inputs []Need
	var names, withMarkers, withDefaults, withInputs []string
	var required bool
	for _, match := range Placeholder.FindAllStringSubmatch(raw, -1) {
		name := match[1]
		if slices.Contains(names, name) {
			continue
		}
		input, ok := lookup(name)
		if !ok {
			return "", nil, fmt.Errorf("server URL variable %q is undeclared", name)
		}
		input.Name = EnvName(name)
		if strings.Trim(input.Name[3:], "_") == "" {
			return "", nil, fmt.Errorf("invalid server URL variable %q", name)
		}
		inputs = append(inputs, Need{Input: input, Source: "server variable " + name})
		marker := fmt.Sprintf("9%018o", len(names))
		names = append(names, name)
		withMarkers = append(withMarkers, match[0], marker)
		sample := "1"
		if input.Default != nil {
			sample = *input.Default
		} else {
			required = true
		}
		withDefaults = append(withDefaults, marker, sample)
		withInputs = append(withInputs, marker, "{"+input.Name+"}")
	}
	defaults, named := strings.NewReplacer(withDefaults...), strings.NewReplacer(withInputs...)
	template := strings.NewReplacer(withMarkers...).Replace(raw)
	if !required && strings.HasPrefix(raw, "{") {
		if byDefault, err := url.Parse(defaults.Replace(template)); err == nil && byDefault.IsAbs() {
			return named.Replace(template), inputs, nil
		}
	}
	address, err := url.Parse(template)
	if err != nil {
		return "", nil, fmt.Errorf("invalid %s URL", kind)
	}
	if location != nil {
		address = location.ResolveReference(address)
	}
	address.Host = strings.ToLower(address.Host)
	if err := CheckServer(address, defaults.Replace(address.Hostname()), defaults.Replace(address.Port())); err != nil {
		return "", nil, fmt.Errorf("%s %w", kind, err)
	}
	return named.Replace(address.String()), inputs, nil
}

// CheckServer refuses an API server om will not send requests to: anything but an https URL with a host and without
// credentials, a query or a fragment, whose port is between 1 and 65535 and whose hostname is an IP address or DNS
// labels. hostname and port are the address's with its server variables filled with their defaults. The error reads
// after the server's name in its source, such as "OpenAPI server".
func CheckServer(address *url.URL, hostname, port string) error {
	if address.Scheme != "https" || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.ForceQuery || address.Fragment != "" {
		return errors.New("must be an HTTPS URL without credentials, query or fragment")
	}
	if port != "" {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return errors.New("port must be between 1 and 65535")
		}
	}
	if !validHostname(hostname) {
		return errors.New("has an invalid hostname")
	}
	return nil
}

func validHostname(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}
