// Package turnstile checks Cloudflare Turnstile tokens with siteverify.
//
//	tv, err := turnstile.New(cfg.Turnstile) // a Config, read with envconfig: `envPrefix:"TURNSTILE_"`
//	err = tv.Verify(ctx, r.PostFormValue("cf-turnstile-response"), clientIP, "login")
//
// Verify passes only on HTTP 200 with success, an allowed hostname and the
// expected action. Anything else is a rejection, Cloudflare being unreachable
// included: every error matches ErrRejected, and ErrUnavailable as well when
// siteverify gave no usable answer. A site turns the check off by config
// during an outage rather than letting everyone through.
package turnstile

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrRejected matches every error of Verify: the visitor is not verified.
	ErrRejected = errors.New("turnstile: rejected")
	// ErrUnavailable matches Verify's errors when siteverify gave no usable
	// answer (unreachable, slow, not 200, or not one JSON object). It matches
	// ErrRejected too.
	ErrUnavailable = fmt.Errorf("%w: siteverify unavailable", ErrRejected)
)

const (
	endpoint         = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	defaultTimeout   = 5 * time.Second
	maxTokenLength   = 2048 // the longest valid token, says Cloudflare
	maxResponseBytes = 64 << 10
)

// Config is what New needs. The env tags suit envconfig, under a prefix.
type Config struct {
	SiteKey string `env:"SITE_KEY"` // the widget's key, which pages show
	Secret  string `env:"SECRET"`
	// Hostnames are the sites the widget may be solved on, matched in any
	// letter case. Cloudflare's test keys answer with "example.com".
	Hostnames []string `env:"HOSTNAMES"`
	// AllowTestKey lets Cloudflare's always-pass test keys through New. With
	// one, the action is not checked (test keys answer with none).
	AllowTestKey bool          `env:"ALLOW_TEST_KEY"`
	Timeout      time.Duration `env:"TIMEOUT"` // how long Verify waits for siteverify; default 5s, not negative
	// Endpoint is siteverify's URL, default Cloudflare's. Only tests set it,
	// in code: no env tag, so no setting left over can send the secret
	// elsewhere and take any answer.
	Endpoint string
}

var testKeyPattern = regexp.MustCompile(`^[1-3]x0{20,}[A-Z]{2}$`)

// UsesTestKey reports whether the site key or secret is one of Cloudflare's
// test keys, which always pass (or always fail).
func (c Config) UsesTestKey() bool {
	return testKeyPattern.MatchString(c.SiteKey) || testKeyPattern.MatchString(c.Secret)
}

// Verifier checks tokens. It is safe for concurrent use.
type Verifier struct {
	secret, endpoint string
	hosts            map[string]bool
	testKey          bool
	client           *http.Client
}

// New returns a Verifier. It refuses a missing secret, no hostnames, a
// negative Timeout, and a Cloudflare test key unless AllowTestKey is set, so
// a test key cannot reach production by mistake. Errors never show the secret.
func New(cfg Config) (*Verifier, error) {
	if cfg.Secret == "" {
		return nil, errors.New("turnstile: empty secret")
	}
	hosts := map[string]bool{}
	for _, h := range cfg.Hostnames {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hosts[h] = true
		}
	}
	if len(hosts) == 0 {
		return nil, errors.New("turnstile: no hostnames")
	}
	testKey := cfg.UsesTestKey()
	if testKey && !cfg.AllowTestKey {
		return nil, errors.New("turnstile: a test key is configured but AllowTestKey is not set")
	}
	if cfg.Timeout < 0 {
		// http.Client takes a negative Timeout as no limit.
		return nil, errors.New("turnstile: Timeout is negative")
	}
	return &Verifier{
		secret:   cfg.Secret,
		endpoint: cmp.Or(cfg.Endpoint, endpoint),
		hosts:    hosts,
		testKey:  testKey,
		client: &http.Client{
			Timeout: cmp.Or(cfg.Timeout, defaultTimeout),
			// only siteverify itself may answer
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Verify checks token, sending remoteIP (the visitor's, may be empty) along.
// A non-empty action must be the one the widget was rendered with. It returns
// nil, or an error matching ErrRejected (and ErrUnavailable if siteverify gave
// no usable answer).
func (v *Verifier) Verify(ctx context.Context, token, remoteIP, action string) error {
	if token == "" || len(token) > maxTokenLength {
		return fmt.Errorf("%w: token missing or too long", ErrRejected)
	}
	form := url.Values{"secret": {v.secret}, "response": {token}}
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	// the whole body must arrive: a success cut short is no answer
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return fmt.Errorf("%w: response unreadable or too long", ErrUnavailable)
	}
	r, err := decode(body)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	switch {
	case !r.success:
		return fmt.Errorf("%w: %q", ErrRejected, r.errCodes)
	case !v.hosts[strings.ToLower(r.hostname)]:
		return fmt.Errorf("%w: hostname %q not allowed", ErrRejected, r.hostname)
	case action != "" && r.action != action && !(v.testKey && r.testing):
		// the response's testing flag alone is not trusted
		return fmt.Errorf("%w: action %q, want %q", ErrRejected, r.action, action)
	}
	return nil
}

type answer struct {
	success          bool
	errCodes         []string
	hostname, action string
	testing          bool // metadata.result_with_testing_key
}

// decode reads body as exactly one JSON object with no key twice in any
// letter case, so no field can say two things (encoding/json alone keeps the
// last duplicate and folds case), and hostname and action strings.
func decode(body []byte) (answer, error) {
	var a answer
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return a, errors.New("not a JSON object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return a, err
		}
		key := strings.ToLower(tok.(string))
		if _, dup := fields[key]; dup {
			return a, fmt.Errorf("duplicate key %q", key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return a, err
		}
		fields[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return a, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return a, errors.New("data after the object")
	}
	a.success = string(fields["success"]) == "true"
	json.Unmarshal(fields["error-codes"], &a.errCodes)
	if !a.success {
		return a, nil // an ordinary failure is a rejection, not a bad answer
	}
	var err error
	if a.hostname, err = str(fields, "hostname"); err != nil {
		return a, err
	}
	if a.action, err = str(fields, "action"); err != nil {
		return a, err
	}
	if raw, ok := fields["metadata"]; ok {
		var m struct {
			Testing bool `json:"result_with_testing_key"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return a, err
		}
		a.testing = m.Testing
	}
	return a, nil
}

// str returns the string field key, "" if it is absent, or an error if it is
// anything but a string (null included).
func str(fields map[string]json.RawMessage, key string) (string, error) {
	raw, ok := fields[key]
	if !ok {
		return "", nil
	}
	var s string
	if raw[0] != '"' {
		return "", fmt.Errorf("%s is not a string", key)
	}
	err := json.Unmarshal(raw, &s)
	return s, err
}
