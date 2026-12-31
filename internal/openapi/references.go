package openapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/holon-sh/om/discover"
	"github.com/holon-sh/om/internal/core"
)

// references reads, for kin-openapi's loader, the documents a description's [Reference Objects] name. A relative
// reference resolves against the URI of the document it is in ([OAS §4.6.1]), so where the description's first
// document came from decides what may be read: through transport, an HTTPS URL as [discover.Get] fetches one; and
// only for a document at a file URL, a file. Each document is read once, and all of them, the first included, within
// core.DocumentLimit.
//
// [Reference Objects]: https://spec.openapis.org/oas/v3.1.1.html#reference-object
// [OAS §4.6.1]: https://spec.openapis.org/oas/v3.1.1.html#relative-references-in-api-description-uris
type references struct {
	location  *url.URL // of the first document; empty when unknown
	transport http.RoundTripper
	left      int               // how much more may be read
	read      map[string][]byte // the documents read, the first included, by URL
}

// readURI is an openapi3.ReadFromURIFunc. kin-openapi resolves a relative reference before handing it over, except an
// absolute path or a network path (//host/path), which it hands over without the URI of the document it is in: readURI
// resolves that against the first document's location instead. When that location has no host, a network path is read
// over HTTPS, the only scheme with a host om reads.
func (r *references) readURI(loader *openapi3.Loader, u *url.URL) ([]byte, error) {
	if u.Scheme == "" {
		u = r.location.ResolveReference(u)
		if u.Host != "" && r.location.Host == "" {
			u.Scheme = "https"
		}
	}
	at := *u
	at.Fragment, at.RawFragment = "", ""
	key := at.String()
	if data, ok := r.read[key]; ok {
		return data, nil
	}
	data, err := r.get(loader.Context, &at)
	if err == nil && len(data) > r.left {
		err = fmt.Errorf("the description exceeds %d MiB", core.DocumentLimit>>20)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	r.left -= len(data)
	r.read[key] = data
	return data, nil
}

func (r *references) get(ctx context.Context, u *url.URL) ([]byte, error) {
	switch {
	case u.Scheme == "":
		return nil, errors.New("a relative reference needs the document's location, which is unknown")
	case u.Scheme == "https":
		target, err := discover.ParseTarget(u.String())
		if err != nil {
			return nil, err
		}
		if r.transport == nil {
			return nil, errors.New("om was given no transport to fetch it")
		}
		data, _, err := discover.Get(ctx, r.transport, target)
		return data, err
	case u.Scheme == "file" && u.Host == "" && r.location.Scheme == "file":
		file, err := os.Open(filepath.FromSlash(u.Path))
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return discover.Read(file)
	}
	return nil, errors.New("a reference must be an HTTPS URL, or, from a local document, a file")
}
