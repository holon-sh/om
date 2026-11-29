package core

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var dnsLabel = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// CheckServer refuses an API server om will not send requests to: anything but an https URL with a host and without
// credentials, a query or a fragment, whose port is between 1 and 65535 and whose hostname is an IP address or DNS
// labels. hostname is the address's hostname with its server variables filled with their defaults. The error reads
// after the server's name in its source, such as "OpenAPI server".
func CheckServer(address *url.URL, hostname string) error {
	if address.Scheme != "https" || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.ForceQuery || address.Fragment != "" {
		return errors.New("must be an HTTPS URL without credentials, query or fragment")
	}
	if port := address.Port(); port != "" {
		if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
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
