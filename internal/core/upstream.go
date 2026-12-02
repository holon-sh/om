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
	// Server is the URL template a request's Path is appended to unless the request names its own; Inputs with a
	// Default fill the {name} variables of either.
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
	return u.read(response)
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
		answer, err := u.read(response)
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
	r := request
	r.Header, r.Query, r.Cookies = request.Header.Clone(), slices.Clone(request.Query), slices.Clone(request.Cookies)
	if r.Header == nil {
		r.Header = http.Header{}
	}
	for _, credential := range request.Security {
		if err := credential.attach(&r, lookup); err != nil {
			return nil, err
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
		return nil, err
	}
	sent.Header = r.Header
	SetUserAgent(sent.Header)
	if len(r.Cookies) != 0 {
		sent.Header.Set("Cookie", Join(r.Cookies, "; "))
	}
	return sent, nil
}

func (u Upstream) read(response *http.Response) (Response, error) {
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

func (u Upstream) serverURL(template string, lookup func(string) (string, bool)) (string, error) {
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
