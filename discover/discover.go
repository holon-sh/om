// Package discover finds the OpenAPI description of an API from an HTTPS URL.
package discover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// Get fetches the document at target through transport and returns it with the URL it was
// served from after redirects. Any status other than 200 is an error.
//
// Get is temporary: Find replaces it once discovery lands.
func Get(ctx context.Context, transport http.RoundTripper, target Target) ([]byte, Target, error) {
	response, err := fetch(ctx, transport, target, "")
	if err != nil {
		return nil, Target{}, err
	}
	if response.status != http.StatusOK {
		return nil, Target{}, fmt.Errorf("document request returned HTTP %d", response.status)
	}
	return response.body, response.url, nil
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
