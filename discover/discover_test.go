package discover_test

import (
	"bytes"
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
