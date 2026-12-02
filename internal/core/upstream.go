package core

import (
	"bytes"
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
	return u.read(response)
}

// Unopened is the answer of an API that did not open an event stream: any status but 200, or any media type but
// text/event-stream, which the [event stream] processing model fails a connection for. [Subscription.Refused] reads
// it as a tool call of the same protocol would.
//
// [event stream]: https://html.spec.whatwg.org/multipage/server-sent-events.html#sse-processing-model
type Unopened struct{ Response }

func (u Unopened) Error() string { return string(u.Refusal()) }

// Oversized ends a stream whose next event is larger than one event may be. Reading on would need the event's end,
// which is as far away as the event is large.
const Oversized Refusal = "An upstream event exceeds 1 MiB."

// Subscribe sends request, asking for text/event-stream, the one answer it opens, and holds that answer open as an
// event stream, which ranging over the result reads. Where [Upstream.Exchange] bounds a whole exchange, Subscribe
// bounds what a stream allows: no redirects, and 1 MiB for each event. It sets no deadline for the answer to begin,
// since an API may send its headers with its first event; the caller decides how long to wait before it tells its
// client. The stream itself lasts until ctx ends, the API ends it, or the caller stops ranging, each of which closes
// the connection.
//
// The server URL, the credentials and the User-Agent are those of an Exchange, read once, as the stream opens: a
// credential that expires ends the stream when the API closes it, and the client's next events/stream reads a fresh
// one.
//
// An answer that opens no stream is an [Unopened] error, read within Exchange's limits. The range yields an error as
// its last pair when the stream ends any other way than cleanly; [Oversized] is an event over the limit. The stream is
// read by [readEvents] from the last event ID the request sent as Last-Event-ID, as an EventSource that reconnects
// keeps it, and a retry field is read and dropped: om never reconnects on its own.
func (u Upstream) Subscribe(ctx context.Context, request Request) (iter.Seq2[Item, error], error) {
	sent, err := u.prepare(ctx, request)
	if err != nil {
		return nil, err
	}
	sent.Header.Set("Accept", EventStream)
	// The client's Timeout would end the stream with the exchange's 30 seconds.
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
	return func(yield func(Item, error) bool) {
		defer response.Body.Close()
		for item, err := range readEvents(response.Body, request.Header.Get("Last-Event-ID"), eventLimit) {
			if !yield(item, err) {
				return
			}
		}
	}, nil
}

// EventStream is the media type of a [server-sent event] stream, which OpenAPI 3.2 lists among the [sequential media
// types]: a stream of items with no end the format defines.
//
// [server-sent event]: https://html.spec.whatwg.org/multipage/server-sent-events.html#text/event-stream
// [sequential media types]: https://spec.openapis.org/oas/v3.2.0.html#sequential-media-types
const EventStream = "text/event-stream"

// eventLimit is the most one upstream event may hold, as a tool's result may.
const eventLimit = 1 << 20

// prepare is request as it is sent: the server URL filled from the inputs, the credentials attached, and om's
// User-Agent. It is the one place an exchange and an event stream read an input's value.
func (u Upstream) prepare(ctx context.Context, request Request) (*http.Request, error) {
	lookup := func(name string) (string, bool) { return u.lookup(ctx, name) }
	server, err := u.serverURL(lookup)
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

// read is response, its body read within core's limits.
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

func (u Upstream) serverURL(lookup func(string) (string, bool)) (string, error) {
	server := u.Server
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
		server = strings.ReplaceAll(server, "{"+input.Name+"}", Encode(value))
	}
	if _, err := url.Parse(server); err != nil {
		return "", Refusal("The server variables do not form a valid API server URL.")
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
