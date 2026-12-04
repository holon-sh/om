package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type probeRequestless struct{ status int }

func (p probeRequestless) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: p.status, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("no"))}, nil
}

func probeUpstream(status int) Upstream {
	return NewUpstream("https://api.example.com/v1", nil, func(context.Context, string) (string, bool) { return "", false }, probeRequestless{status})
}

// P2: a stream the API does not open is answered with the URL that was sent, whatever the transport.
func TestProbeT1SubscribeWithoutRequest(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Subscribe panicked: %v", r)
		}
	}()
	_, err := probeUpstream(http.StatusForbidden).Subscribe(t.Context(), Request{Method: http.MethodGet, Path: "/s"}, "")
	var unopened Unopened
	if !errors.As(err, &unopened) {
		t.Fatalf("err %v, want Unopened", err)
	}
	if unopened.URL == nil || unopened.URL.String() != "https://api.example.com/v1/s" {
		t.Fatalf("URL %v, want the sent URL", unopened.URL)
	}
}

// P2b: Exchange reports the URL that was sent.
func TestProbeT1ExchangeWithoutRequest(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Exchange panicked: %v", r)
		}
	}()
	response, err := probeUpstream(http.StatusOK).Exchange(t.Context(), Request{Method: http.MethodGet, Path: "/e"})
	if err != nil || response.URL == nil || response.URL.String() != "https://api.example.com/v1/e" {
		t.Fatalf("Exchange = %+v, %v", response, err)
	}
}
