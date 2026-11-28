package discover_test

import (
	"bytes"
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
