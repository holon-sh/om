package core

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Upstream sends requests to the API at Server. It is the only place om reads an input's value and the only place an
// upstream exchange is bounded, so every protocol gets the same limits: 30 seconds, no redirects, 1 MiB. A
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
	sent, err := u.prepare(ctx, request)
	if err != nil {
		return Response{}, err
	}
	response, err := u.client.Do(sent)
	if err != nil {
		return Response{}, unanswered(err)
	}
	defer response.Body.Close()
	return u.read(response, sent.URL)
}

type Unopened struct{ Response }

func (u Unopened) Error() string { return string(u.Refusal()) }

const Oversized Refusal = "An upstream event exceeds 1 MiB."

// Subscribe sends request for an [event stream], resuming after lastEventID as [Last-Event-ID] when it is not empty,
// and holds the answer open for as long as ctx and the API allow, with no redirects and each event within the limit
// of a tool's result. An answer that is not 200 with text/event-stream is [Unopened], as the stream's
// [processing model] fails it.
//
// [event stream]: https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation
// [Last-Event-ID]: https://html.spec.whatwg.org/multipage/server-sent-events.html#the-last-event-id-header
// [processing model]: https://html.spec.whatwg.org/multipage/server-sent-events.html#sse-processing-model
func (u Upstream) Subscribe(ctx context.Context, request Request, lastEventID string) (iter.Seq2[dispatched, error], error) {
	sent, err := u.prepare(ctx, request)
	if err != nil {
		return nil, err
	}
	sent.Header.Set("Accept", EventStream)
	if lastEventID != "" {
		sent.Header.Set("Last-Event-ID", lastEventID)
	}
	client := *u.client
	client.Timeout = 0
	response, err := client.Do(sent)
	if err != nil {
		return nil, unanswered(err)
	}
	if media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); response.StatusCode != http.StatusOK || media != EventStream {
		defer response.Body.Close()
		answer, err := u.read(response, sent.URL)
		if err != nil {
			return nil, err
		}
		return nil, Unopened{answer}
	}
	return func(yield func(dispatched, error) bool) {
		defer response.Body.Close()
		for next, err := range readEvents(response.Body, lastEventID, u.limit) {
			if !yield(next, err) {
				return
			}
		}
	}, nil
}

const EventStream = "text/event-stream"

func (u Upstream) prepare(ctx context.Context, request Request) (*http.Request, error) {
	lookup := func(name string) (string, bool) { return u.lookup(ctx, name) }
	server, err := u.serverURL(cmp.Or(request.Server, u.Server), lookup)
	if err != nil {
		return nil, err
	}
	for _, credential := range request.Security {
		if err := credential.attach(&request, lookup); err != nil {
			return nil, err
		}
	}
	target := strings.TrimSuffix(server, "/") + request.Path
	if request.Path == "" {
		target = server
	}
	if len(request.Query) != 0 {
		target += "?" + Join(request.Query, "&")
	}
	var body io.Reader
	if request.Body != nil {
		body = bytes.NewReader(request.Body)
	}
	sent, err := http.NewRequestWithContext(ctx, request.Method, target, body)
	if err != nil {
		return nil, err
	}
	sent.Header = request.Header
	SetUserAgent(sent.Header)
	if len(request.Cookies) != 0 {
		sent.Header.Set("Cookie", Join(request.Cookies, "; "))
	}
	return sent, nil
}

func (u Upstream) read(response *http.Response, target *url.URL) (Response, error) {
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(u.limit)+1))
	switch {
	case err != nil:
		return Response{}, unanswered(err)
	case len(data) > u.limit:
		return Response{}, Refusal(fmt.Sprintf("The upstream response exceeds %d MiB.", u.limit>>20))
	}
	if response.Request != nil && response.Request.URL != nil {
		target = response.Request.URL
	}
	return Response{Status: response.StatusCode, Header: response.Header, Body: string(data), URL: target, Trailer: response.Trailer, ProtoMajor: response.ProtoMajor}, nil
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

func (u Upstream) serverURL(template string, lookup func(string) (string, bool)) (string, error) {
	if !strings.Contains(template, "{") {
		return template, nil
	}
	server, scheme := template, ""
	for _, input := range u.Inputs {
		variable := "{" + input.Name + "}"
		if input.Default == nil || !strings.Contains(template, variable) {
			continue
		}
		value, ok := lookup(input.Name)
		if !ok {
			value = *input.Default
		}
		if input.Choices != nil && !slices.Contains(input.Choices, value) || value == "." || value == ".." {
			return "", Refusal(fmt.Sprintf("Environment variable %s is not a permitted server value.", input.Name))
		}
		if strings.HasPrefix(template, variable) {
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
		if err := CheckServer(address, address.Hostname(), address.Port()); err != nil {
			return "", Refusal(fmt.Sprintf("The API server %v; set environment variable %s.", err, scheme))
		}
	}
	return server, nil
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

var dnsLabel = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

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
	if _, err := netip.ParseAddr(hostname); err != nil && (len(hostname) > 253 || slices.ContainsFunc(strings.Split(hostname, "."), func(l string) bool { return !dnsLabel.MatchString(l) })) {
		return errors.New("has an invalid hostname")
	}
	return nil
}

// Endpoint is raw as the server of a model whose source names one endpoint, such as a GraphQL or gRPC API: an API
// server om sends to, with a lowercase host. It has no server variables, so it is a plain URL a host may replace. kind
// names the endpoint in an error, such as "GraphQL".
func Endpoint(kind, raw string) (*url.URL, error) {
	address, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s endpoint URL", kind)
	}
	address.Host = strings.ToLower(address.Host)
	if err := CheckServer(address, address.Hostname(), address.Port()); err != nil {
		return nil, fmt.Errorf("%s endpoint %w", kind, err)
	}
	return address, nil
}

// SetUserAgent names om in header's [User-Agent], unless header already has one. It leaves header alone in a browser,
// which names itself and, in WebKit, sends a CORS preflight for a request whose User-Agent is set.
//
// [User-Agent]: https://www.rfc-editor.org/rfc/rfc9110.html#section-10.1.5
func SetUserAgent(header http.Header) {
	if _, set := header["User-Agent"]; !set && runtime.GOOS != "js" {
		header.Set("User-Agent", userAgent)
	}
}

// userAgent is om's product, with the version of its module when the build knows it. om is the main module or, in a
// library host, a dependency.
var userAgent = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, module := range append(info.Deps, &info.Main) {
			version, known := strings.CutPrefix(cmp.Or(module.Replace, module).Version, "v")
			if module.Path == "github.com/holon-sh/om" && known {
				return "om/" + version
			}
		}
	}
	return "om"
}()
