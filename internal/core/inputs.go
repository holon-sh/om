package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Lookup supplies an input's value by name. A credential whose value is empty counts as missing, except a [Basic]
// password, which is missing when it is not found; a server variable that is not found takes its default.
type Lookup func(ctx context.Context, name string) (string, bool)

// Input is a value the host supplies by name, as om.Input documents. A credential with Authorization is sent as a
// [Bearer] token.
type Input struct {
	Name          string         `json:"name"`
	Default       *string        `json:"default,omitempty"`
	Choices       []string       `json:"choices,omitempty"`
	Authorization *Authorization `json:"authorization,omitempty"`
}

// Authorization is the [RFC 8414 §2] issuer of the authorization server that issues an access token and the scopes the
// operations that send it require.
//
// [RFC 8414 §2]: https://www.rfc-editor.org/rfc/rfc8414.html#section-2
type Authorization struct {
	Issuer string   `json:"issuer"`
	Scopes []string `json:"scopes,omitempty"`
}

// Credential is where a request carries a secret input. Only core implements it, because only core reads secrets.
type Credential interface {
	wire() credential
	attach(*Request, func(string) (string, bool)) error
}

// Location is where an API key goes.
type Location string

const (
	Header Location = "header"
	Query  Location = "query"
	Cookie Location = "cookie"
)

// APIKey sends Input's value as the header, query parameter or cookie Name.
type APIKey struct {
	In    Location
	Name  string
	Input string
}

// Bearer sends Input's value as an [RFC 6750 §2.1] bearer token.
//
// [RFC 6750 §2.1]: https://www.rfc-editor.org/rfc/rfc6750.html#section-2.1
type Bearer struct {
	Input string
}

// Basic sends the Username and Password inputs as [RFC 7617 §2] basic credentials. The host must set the password, but
// may set it to nothing: the scheme gives it no minimum length.
//
// [RFC 7617 §2]: https://www.rfc-editor.org/rfc/rfc7617.html#section-2
type Basic struct {
	Username string
	Password string
}

// Security is every credential one request carries. Its JSON is strict: a credential kind this version of om does not
// attach fails to decode, so no model is served without the credentials it declares.
type Security []Credential

type credential struct {
	Kind     string   `json:"kind"`
	In       Location `json:"in,omitempty"`
	Name     string   `json:"name,omitempty"`
	Input    string   `json:"input,omitempty"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
}

func (k APIKey) wire() credential {
	return credential{Kind: "apiKey", In: k.In, Name: k.Name, Input: k.Input}
}
func (b Bearer) wire() credential { return credential{Kind: "bearer", Input: b.Input} }
func (b Basic) wire() credential {
	return credential{Kind: "basic", Username: b.Username, Password: b.Password}
}

func (s Security) MarshalJSON() ([]byte, error) {
	wire := make([]credential, len(s))
	for i, c := range s {
		wire[i] = c.wire()
	}
	return json.Marshal(wire)
}

func (s *Security) UnmarshalJSON(data []byte) error {
	var wire []credential
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*s = make(Security, len(wire))
	for i, c := range wire {
		switch {
		case c.Kind == "apiKey" && slices.Contains([]Location{Header, Query, Cookie}, c.In):
			(*s)[i] = APIKey{c.In, c.Name, c.Input}
		case c.Kind == "bearer":
			(*s)[i] = Bearer{c.Input}
		case c.Kind == "basic":
			(*s)[i] = Basic{c.Username, c.Password}
		default:
			return fmt.Errorf("unknown credential %q in %q", c.Kind, c.In)
		}
	}
	return nil
}

func secret(name string, lookup func(string) (string, bool)) (string, error) {
	value, _ := lookup(name)
	if value == "" {
		return "", missing(name)
	}
	return value, nil
}

func missing(name string) error {
	return Refusal(fmt.Sprintf("Missing credential environment variable %s.", name))
}

// cookieValue matches a cookie-value: https://www.rfc-editor.org/rfc/rfc6265#section-4.1.1
var cookieValue = regexp.MustCompile(`^[\x21\x23-\x2B\x2D-\x3A\x3C-\x5B\x5D-\x7E]+$`)

func (k APIKey) attach(r *Request, lookup func(string) (string, bool)) error {
	value, err := secret(k.Input, lookup)
	if err != nil {
		return err
	}
	switch k.In {
	case Header:
		r.Header.Set(k.Name, value)
	case Query:
		r.Query = set(r.Query, Encode(k.Name), Encode(value))
	case Cookie:
		if !cookieValue.MatchString(value) {
			return Refusal(fmt.Sprintf("Environment variable %s is not a valid cookie value.", k.Input))
		}
		r.Cookies = set(r.Cookies, Encode(k.Name), value)
	}
	return nil
}

func (b Bearer) attach(r *Request, lookup func(string) (string, bool)) error {
	token, err := secret(b.Input, lookup)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func (b Basic) attach(r *Request, lookup func(string) (string, bool)) error {
	username, err := secret(b.Username, lookup)
	if err != nil {
		return err
	}
	if strings.Contains(username, ":") {
		return Refusal(fmt.Sprintf("Environment variable %s must be a username without a colon.", b.Username))
	}
	password, ok := lookup(b.Password)
	if !ok {
		return missing(b.Password)
	}
	r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
	return nil
}

var envChars = regexp.MustCompile(`[^A-Z0-9]`)

// EnvName is the input name om gives a value that name identifies in its source, such as a security scheme or a
// server variable.
func EnvName(name string) string {
	return "OM_" + envChars.ReplaceAllString(strings.ToUpper(name), "_")
}

var httpToken = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// SendableHeader reports whether om may set a request header named name: an [RFC 9110] token that is not a header the
// transport owns, nor Accept or Content-Type, which om sets itself and a credential sent in them would replace.
//
// [RFC 9110]: https://www.rfc-editor.org/rfc/rfc9110.html#section-5.6.2
func SendableHeader(name string) bool {
	return httpToken.MatchString(name) && !slices.Contains([]string{
		"accept", "connection", "content-length", "content-type", "cookie", "host", "proxy-authorization",
		"te", "trailer", "transfer-encoding", "upgrade",
	}, strings.ToLower(name))
}

// SendableMethod reports whether every host sends method unchanged: an [RFC 9110] token, which is case-sensitive, that
// [Fetch] neither refuses, as it does CONNECT, TRACE and TRACK in any case, nor normalizes, as it does DELETE, GET, HEAD,
// OPTIONS, POST and PUT in any case but uppercase.
//
// [RFC 9110]: https://www.rfc-editor.org/rfc/rfc9110.html#section-9.1
// [Fetch]: https://fetch.spec.whatwg.org/#methods
func SendableMethod(method string) bool {
	upper := strings.ToUpper(method)
	return httpToken.MatchString(method) && !slices.Contains([]string{"CONNECT", "TRACE", "TRACK"}, upper) &&
		(upper == method || !slices.Contains([]string{"DELETE", "GET", "HEAD", "OPTIONS", "POST", "PUT"}, upper))
}

// CookieName reports whether name can name a cookie.
func CookieName(name string) bool { return httpToken.MatchString(name) }
