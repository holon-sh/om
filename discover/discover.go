// Package discover finds the OpenAPI description of an API from an HTTPS URL.
package discover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Target is an HTTPS URL without credentials or a fragment. It is the only
// kind of URL discovery requests, so the rule is checked once, here.
type Target struct{ url url.URL }

// ParseTarget parses raw as a Target.
func ParseTarget(raw string) (Target, error) {
	u, err := url.Parse(raw)
	if err != nil || !httpsURL(u) {
		return Target{}, errors.New("document URL must be HTTPS without credentials or a fragment")
	}
	return Target{*u}, nil
}

// URL returns a copy of the target's URL.
func (t Target) URL() *url.URL {
	u := t.url
	return &u
}

func (t Target) String() string { return t.url.String() }

func httpsURL(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

const limit = 32 << 20

// Read reads one document, refusing more than 32 MiB.
func Read(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if len(data) > limit {
		return nil, errors.New("OpenAPI document exceeds 32 MiB")
	}
	return data, err
}

// response is a fetched response. Only a 200 response's body is read, through Read.
type response struct {
	url    Target // after redirects
	status int
	header http.Header
	body   []byte
}

// fetch performs one GET of target through transport, following at most 10 redirects, each to
// a URL that is itself a valid Target. accept, when non-empty, is sent as the Accept header. A
// status other than 200 is not an error, and its body is not read.
func fetch(ctx context.Context, transport http.RoundTripper, target Target, accept string) (response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return response{}, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	client := http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !httpsURL(req.URL) {
				return errors.New("invalid document redirect")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	// CheckRedirect has held every redirect to the Target rule.
	fetched := response{url: Target{*resp.Request.URL}, status: resp.StatusCode, header: resp.Header}
	if fetched.status == http.StatusOK {
		if fetched.body, err = Read(resp.Body); err != nil {
			return response{}, err
		}
	}
	return fetched, nil
}

// Description is an OpenAPI description, where it was read from, and the requests that led to it. Data and
// Location are compile.Compile's arguments.
type Description struct {
	Data     []byte
	Location *url.URL
	Trail    []Step
}

// NotFoundError reports that nothing in Trail led to a description.
type NotFoundError struct {
	Target Target
	Trail  []Step
}

func (e *NotFoundError) Error() string {
	var message strings.Builder
	fmt.Fprintf(&message, "no OpenAPI description found for %s; tried:", e.Target)
	for _, step := range e.Trail {
		outcome := fmt.Sprintf("HTTP %d", step.Status)
		if step.Err != nil {
			outcome = step.Err.Error()
		}
		fmt.Fprintf(&message, "\n  %s (%s, %s)", step.URL, outcome, step.Via)
	}
	return message.String()
}

// budget is how many requests one discovery makes at most.
const budget = 8

// Find requests target and follows what it publishes to a description, depth first, making at most 8 requests and
// none twice. When nothing is left to follow it asks the target's origin for its API catalog ([RFC 9727 §2]). A
// request that fails is recorded in the trail and discovery goes on, unless ctx is done, which returns ctx.Err(). A
// catalog that lists APIs, none of them the target, is a *ChoiceError unless something else leads to a description;
// otherwise finding none is a *NotFoundError.
//
// [RFC 9727 §2]: https://www.rfc-editor.org/rfc/rfc9727.html#section-2
func Find(ctx context.Context, transport http.RoundTripper, target Target) (Description, error) {
	// Requests a response leads to go on the front of the queue, so the well-known catalog is tried last.
	wellKnown := Target{url.URL{Scheme: "https", Host: target.url.Host, Path: "/.well-known/api-catalog"}}
	queue := []request{{target, Given}, {wellKnown, WellKnown}}
	requested := map[string]bool{}
	var trail []Step
	var choice error
	for len(queue) > 0 && len(trail) < budget {
		req := queue[0]
		queue = queue[1:]
		key := req.url.String()
		if requested[key] {
			continue
		}
		requested[key] = true
		step := Step{URL: req.url, Via: req.via}
		fetched, err := fetch(ctx, transport, req.url, req.via.accept())
		if ctx.Err() != nil {
			return Description{}, ctx.Err()
		}
		if err != nil {
			// One unreachable link does not end discovery; the trail records why it led nowhere.
			step.Err = err
			trail = append(trail, step)
			continue
		}
		step.Status = fetched.status
		trail = append(trail, step)
		r := parse(fetched)
		if r.description != nil {
			return Description{Data: r.description, Location: fetched.url.URL(), Trail: trail}, nil
		}
		more, err := next(target, r)
		if err != nil && choice == nil {
			choice = err
		}
		queue = append(more, queue...)
	}
	if choice != nil {
		return Description{}, choice
	}
	return Description{}, &NotFoundError{Target: target, Trail: trail}
}
