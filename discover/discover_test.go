package discover_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holon-sh/om/discover"
)

func TestParseTarget(t *testing.T) {
	for _, test := range []struct {
		raw string
		ok  bool
	}{
		{"https://api.example.test/v1?x=1", true},
		{"http://api.example.test", false},
		{"https://user:secret@api.example.test", false},
		{"https://api.example.test/#top", false},
		{"https:///v1", false},
		{"https://api.example.test/%zz", false},
	} {
		target, err := discover.ParseTarget(test.raw)
		if ok := err == nil; ok != test.ok {
			t.Errorf("ParseTarget(%q) error = %v, want ok %v", test.raw, err, test.ok)
		} else if ok && target.String() != test.raw {
			t.Errorf("ParseTarget(%q) = %q", test.raw, target)
		}
	}
}

func TestTargetURLIsCopy(t *testing.T) {
	target, err := discover.ParseTarget("https://api.example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	target.URL().Scheme = "http"
	if got := target.URL().Scheme; got != "https" {
		t.Errorf("scheme after mutating a copy = %q", got)
	}
}

func TestGet(t *testing.T) {
	accepts := make(chan []string, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "/openapi.yaml", http.StatusFound)
		case "/insecure":
			http.Redirect(w, r, "http://api.example.test/openapi.yaml", http.StatusFound)
		case "/openapi.yaml":
			accepts <- r.Header.Values("Accept")
			io.WriteString(w, "openapi: 3.1.0")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for _, test := range []struct {
		path, location, err string
	}{
		{path: "/openapi.yaml", location: "/openapi.yaml"},
		{path: "/moved", location: "/openapi.yaml"},
		{path: "/insecure", err: "invalid document redirect"},
		{path: "/missing", err: "document request returned HTTP 404"},
	} {
		target, err := discover.ParseTarget(server.URL + test.path)
		if err != nil {
			t.Fatal(err)
		}
		data, location, err := discover.Get(t.Context(), server.Client().Transport, target)
		if test.err != "" {
			if err == nil || !strings.Contains(err.Error(), test.err) {
				t.Errorf("Get(%s) error = %v, want %q", test.path, err, test.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Get(%s): %v", test.path, err)
		}
		if string(data) != "openapi: 3.1.0" || location.String() != server.URL+test.location {
			t.Errorf("Get(%s) = %q from %s", test.path, data, location)
		}
		if accept := <-accepts; accept != nil {
			t.Errorf("Get(%s) sent Accept %q", test.path, accept)
		}
	}
}

func TestRead(t *testing.T) {
	const limit = 32 << 20
	for _, test := range []struct {
		size int
		ok   bool
	}{
		{limit, true},
		{limit + 1, false},
	} {
		data, err := discover.Read(bytes.NewReader(make([]byte, test.size)))
		if ok := err == nil; ok != test.ok || ok && len(data) != test.size {
			t.Errorf("Read(%d bytes) = %d bytes, %v", test.size, len(data), err)
		}
	}
}
