package core

import (
	"cmp"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
)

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
