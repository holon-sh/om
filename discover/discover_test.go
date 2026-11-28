package discover_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/holon-sh/om/discover"
)

func TestParseTargetRefuses(t *testing.T) {
	for _, raw := range []string{
		"http://api.example.test",
		"https://user:secret@api.example.test",
		"https://api.example.test/#top",
		"https:///v1",
		"https://api.example.test/%zz",
	} {
		if _, err := discover.ParseTarget(raw); err == nil {
			t.Errorf("ParseTarget(%q) succeeded", raw)
		}
	}
}

func TestGet(t *testing.T) {
	const document = "openapi: 3.1.0"
	insecure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, document) }))
	defer insecure.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "/openapi.yaml", http.StatusFound)
		case "/insecure":
			http.Redirect(w, r, insecure.URL, http.StatusFound)
		case "/openapi.yaml":
			io.WriteString(w, document)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	get := func(path string) ([]byte, discover.Target, error) {
		target, err := discover.ParseTarget(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		return discover.Get(t.Context(), server.Client().Transport, target)
	}
	if data, location, err := get("/moved"); err != nil || string(data) != document || location.String() != server.URL+"/openapi.yaml" {
		t.Errorf("Get(/moved) = %q from %s, %v", data, location, err)
	}
	for _, path := range []string{"/insecure", "/missing"} {
		if _, _, err := get(path); err == nil {
			t.Errorf("Get(%s) succeeded", path)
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
