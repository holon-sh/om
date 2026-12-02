package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Upstream sends requests to the API at Server. It is the only place om reads an input's value and the only place an
// upstream exchange is bounded, so every protocol gets the same limits: 30 seconds, no redirects, 1 MiB of UTF-8. A
// host whose transport has a shorter timer, such as a response-header timeout, ends an exchange sooner.
type Upstream struct {
	// Server is the URL template every request's Path is appended to; Inputs with a Default fill its {name} variables.
	Server string
	Inputs []Input
	lookup Lookup
	client *http.Client
	limit  int
}

// NewUpstream is the upstream of the API at server, whose inputs lookup supplies and whose requests transport carries.
func NewUpstream(server string, inputs []Input, lookup Lookup, transport http.RoundTripper) Upstream {
	return Upstream{Server: server, Inputs: inputs, lookup: lookup, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}, limit: 1 << 20}
}

// DocumentLimit is the most om reads of a document, such as an API's description, where a tool's result may hold
// 1 MiB.
const DocumentLimit = 32 << 20

// DocumentTimeout is how long om takes at most to read a document, including any it references.
const DocumentTimeout = 30 * time.Second

// ForDocument is u for an exchange that reads a document rather than a tool's result, within DocumentLimit.
func (u Upstream) ForDocument() Upstream {
	u.limit = DocumentLimit
	return u
}

// Exchange sends request and reads the answer within core's limits.
func (u Upstream) Exchange(ctx context.Context, request Request) (Response, error) {
	lookup := func(name string) (string, bool) { return u.lookup(ctx, name) }
	server, err := u.serverURL(lookup)
	if err != nil {
		return Response{}, err
	}
	r := request
	r.Header, r.Query, r.Cookies = request.Header.Clone(), slices.Clone(request.Query), slices.Clone(request.Cookies)
	if r.Header == nil {
		r.Header = http.Header{}
	}
	for _, credential := range request.Security {
		if err := credential.attach(&r, lookup); err != nil {
			return Response{}, err
		}
	}
	target := strings.TrimSuffix(server, "/") + request.Path
	if request.Path == "" {
		target = server
	}
	if len(r.Query) != 0 {
		target += "?" + Join(r.Query, "&")
	}
	var body io.Reader
	if request.Body != nil {
		body = bytes.NewReader(request.Body)
	}
	sent, err := http.NewRequestWithContext(ctx, request.Method, target, body)
	if err != nil {
		return Response{}, err
	}
	sent.Header = r.Header
	SetUserAgent(sent.Header)
	if len(r.Cookies) != 0 {
		sent.Header.Set("Cookie", Join(r.Cookies, "; "))
	}
	response, err := u.client.Do(sent)
	if err != nil {
		return Response{}, unanswered(err)
	}
	defer response.Body.Close()
	text, err := responseText(response, u.limit)
	if err != nil {
		return Response{}, unanswered(err)
	}
	return Response{Status: response.StatusCode, Header: response.Header, Body: text}, nil
}

// unanswered tells the agent when an exchange ran out of time, whichever timer ended it: this client's 30 seconds, a
// shorter one on the host's transport, or the caller's deadline. Any other transport failure stays unnamed.
func unanswered(err error) error {
	var timer interface{ Timeout() bool }
	if errors.As(err, &timer) && timer.Timeout() {
		return Refusal("The upstream API did not answer in time.")
	}
	return err
}

// serverURL is Server with its variables filled, each value as one encoded segment. A variable Server begins with holds
// the URL's scheme: its value goes in as written, and the server it makes is checked.
func (u Upstream) serverURL(lookup func(string) (string, bool)) (string, error) {
	server, scheme := u.Server, ""
	for _, input := range u.Inputs {
		if input.Default == nil {
			continue
		}
		value, ok := lookup(input.Name)
		if !ok {
			value = *input.Default
		}
		if input.Choices != nil && !slices.Contains(input.Choices, value) || value == "." || value == ".." {
			return "", Refusal(fmt.Sprintf("Environment variable %s is not a permitted server value.", input.Name))
		}
		variable := "{" + input.Name + "}"
		if strings.HasPrefix(u.Server, variable) {
			scheme = input.Name
		} else {
			value = Encode(value)
		}
		server = strings.ReplaceAll(server, variable, value)
	}
	address, err := url.Parse(server)
	if err != nil {
		return "", Refusal("The server variables do not form a valid API server URL.")
	}
	if scheme != "" {
		if err := CheckServer(address, address.Hostname()); err != nil {
			return "", Refusal(fmt.Sprintf("The API server %v; set environment variable %s.", err, scheme))
		}
	}
	return server, nil
}

func responseText(response *http.Response, limit int) (string, error) {
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	switch {
	case err != nil:
		return "", err
	case len(data) > limit:
		return "", Refusal(fmt.Sprintf("The upstream response exceeds %d MiB.", limit>>20))
	case utf8.Valid(data):
		return string(data), nil
	case response.Header.Get("Content-Type") != "":
		return "", Refusal(fmt.Sprintf("The upstream response (%s) is not UTF-8.", response.Header.Get("Content-Type")))
	default:
		return "", Refusal("The upstream response is not UTF-8.")
	}
}

// Encode percent-encodes value for a URL path segment, query or cookie.
func Encode(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

// Join writes pairs as name=value, separated by delimiter.
func Join(pairs []Pair, delimiter string) string {
	fields := make([]string, len(pairs))
	for i, p := range pairs {
		fields[i] = p.Name + "=" + p.Value
	}
	return strings.Join(fields, delimiter)
}

func set(pairs []Pair, name, value string) []Pair {
	return append(slices.DeleteFunc(pairs, func(p Pair) bool { return p.Name == name }), Pair{name, value})
}
