package e2e

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// siteverify fakes Cloudflare: it answers with body (status 200 unless
// status is set) and remembers the last form it got.
type siteverify struct {
	*httptest.Server
	mu     sync.Mutex
	body   string
	status int
	delay  time.Duration
	form   url.Values
	calls  int
}

func newSiteverify(t *testing.T, body string) *siteverify {
	sv := &siteverify{body: body}
	sv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		sv.mu.Lock()
		sv.form, sv.calls = r.PostForm, sv.calls+1
		body, status, delay := sv.body, sv.status, sv.delay
		sv.mu.Unlock()
		select { // stop waiting once the client gave up, so Close need not
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(sv.Close)
	return sv
}

// with runs f on sv under its lock.
func (sv *siteverify) with(f func(*siteverify)) {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	f(sv)
}

func (sv *siteverify) set(body string) { sv.with(func(sv *siteverify) { sv.body = body }) }

const (
	realKey   = "0x4AAAAAAAmadeupsitekey"
	realSec   = "0x4AAAAAAAmadeupsecret"
	okLogin   = `{"success":true,"hostname":"site.example","action":"login","error-codes":[]}`
	testKey   = "1x00000000000000000000AA"
	testSec   = "1x0000000000000000000000000000000AA"
	okTesting = `{"success":true,"hostname":"example.com","action":"","metadata":{"result_with_testing_key":true}}`
)

func turnstileSite(t *testing.T, endpoint string, env ...string) *site {
	return start(t, false, append([]string{
		"TURNSTILE_SITE_KEY=" + realKey, "TURNSTILE_SECRET=" + realSec,
		"TURNSTILE_HOSTNAMES=site.example", "SITEVERIFY_URL=" + endpoint,
		"TURNSTILE_TIMEOUT=300ms",
	}, env...)...)
}

// verify posts token and action; every failure must match ErrRejected.
func verify(t *testing.T, s *site, token, action string, header ...string) (int, string) {
	t.Helper()
	resp, body := s.post(t, "/turnstile", url.Values{"token": {token}, "action": {action}}, header...)
	if want := fmt.Sprint(resp.StatusCode != 200); resp.Header.Get("Rejected") != want {
		t.Errorf("%d: errors.Is(err, ErrRejected) = %s, want %s", resp.StatusCode, resp.Header.Get("Rejected"), want)
	}
	return resp.StatusCode, body
}

func TestTurnstilePasses(t *testing.T) {
	sv := newSiteverify(t, okLogin)
	s := turnstileSite(t, sv.URL)
	if code, body := verify(t, s, "tok123", "login"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := verify(t, s, "tok123", ""); code != 200 { // no action asked: any
		t.Errorf("no action: %d", code)
	}
	sv.with(func(sv *siteverify) {
		if sv.form.Get("secret") != realSec || sv.form.Get("response") != "tok123" || sv.form.Has("remoteip") {
			t.Errorf("siteverify got %v, want no remoteip (visitor IP unknown)", sv.form)
		}
	})
	if code, body := verify(t, s, "tok123", "login", "X-Real-IP", "203.0.113.9"); code != 200 { // from nginx on loopback
		t.Fatalf("with X-Real-IP: %d %s", code, body)
	}
	sv.with(func(sv *siteverify) {
		if got := sv.form.Get("remoteip"); got != "203.0.113.9" {
			t.Errorf("remoteip = %q, want the visitor's", got)
		}
	})
}

func TestTurnstileRejects(t *testing.T) {
	sv := newSiteverify(t, "")
	s := turnstileSite(t, sv.URL, "TURNSTILE_HOSTNAMES=other.example, Site.Example")
	for name, body := range map[string]string{
		"failure":        `{"success":false,"error-codes":["invalid-input-response"]}`,
		"other host":     `{"success":true,"hostname":"evil.example","action":"login"}`,
		"other action":   `{"success":true,"hostname":"site.example","action":"signup"}`,
		"testing flag":   `{"success":true,"hostname":"site.example","action":"","metadata":{"result_with_testing_key":true}}`,
		"success string": `{"success":"true","hostname":"site.example","action":"login"}`,
	} {
		sv.set(body)
		if code, resp := verify(t, s, "tok", "login"); code != 403 {
			t.Errorf("%s: %d %s, want 403", name, code, resp)
		}
	}
	sv.set(`{"success":true,"hostname":"SITE.example","action":"login"}`)
	if code, resp := verify(t, s, "tok", "login"); code != 200 {
		t.Errorf("host in other case: %d %s", code, resp)
	}
}

// Without siteverify's call: no token, or one longer than any real one.
func TestTurnstileTokenChecked(t *testing.T) {
	sv := newSiteverify(t, okLogin)
	s := turnstileSite(t, sv.URL)
	for _, tok := range []string{"", strings.Repeat("t", 2049)} {
		if code, _ := verify(t, s, tok, "login"); code != 403 {
			t.Errorf("token of %d: %d, want 403", len(tok), code)
		}
	}
	if code, _ := verify(t, s, strings.Repeat("t", 2048), "login"); code != 200 {
		t.Errorf("token of 2048: %d", code)
	}
	sv.with(func(sv *siteverify) {
		if sv.calls != 1 {
			t.Errorf("siteverify called %d times, want 1", sv.calls)
		}
	})
}

// No usable answer is no pass: an error status, a redirect, a slow answer,
// or a body that is not exactly one JSON object with each field once.
func TestTurnstileUnavailable(t *testing.T) {
	sv := newSiteverify(t, okLogin)
	s := turnstileSite(t, sv.URL)
	for name, body := range map[string]string{
		"duplicate key": `{"success":false,"Success":true,"hostname":"site.example","action":"login"}`,
		"trailing data": okLogin + `{}`,
		"cut short":     okLogin[:len(okLogin)-1],
		"not an object": `[true]`,
		"host not text": `{"success":true,"hostname":["site.example"],"action":"login"}`,
		"action null":   `{"success":true,"hostname":"site.example","action":null}`,
		// past 64 KB only the start would be read, which here is a whole answer
		"too long": okLogin + strings.Repeat(" ", 64<<10) + `{}`,
	} {
		sv.set(body)
		if code, resp := verify(t, s, "tok", "login"); code != 503 {
			t.Errorf("%s: %d %s, want 503", name, code, resp)
		}
	}
	sv.with(func(sv *siteverify) { sv.body, sv.status = okLogin, 500 })
	if code, _ := verify(t, s, "tok", "login"); code != 503 {
		t.Errorf("status 500: %d, want 503", code)
	}
	sv.with(func(sv *siteverify) { sv.status, sv.delay = 0, time.Second })
	if code, _ := verify(t, s, "tok", "login"); code != 503 {
		t.Errorf("slow: %d, want 503", code)
	}
	sv.with(func(sv *siteverify) { sv.delay = 0 })
	if code, _ := verify(t, turnstileSite(t, sv.URL+"/redirect"), "tok", "login"); code != 503 {
		t.Errorf("redirect followed: %d, want 503", code)
	}
}

// A test key needs ALLOW_TEST_KEY; with it, the answer's missing action passes.
func TestTurnstileTestKey(t *testing.T) {
	sv := newSiteverify(t, okTesting)
	env := []string{"TURNSTILE_SITE_KEY=" + testKey, "TURNSTILE_SECRET=" + testSec,
		"TURNSTILE_HOSTNAMES=example.com", "SITEVERIFY_URL=" + sv.URL}
	_, rec := startFails(t, "", "turnstile", env...)
	if strings.Contains(rec.Str("err"), testSec) {
		t.Errorf("error shows the secret: %v", rec)
	}
	s := start(t, false, append(env, "TURNSTILE_ALLOW_TEST_KEY=true")...)
	if code, body := verify(t, s, "XXXX.DUMMY.TOKEN.XXXX", "login"); code != 200 {
		t.Errorf("test key: %d %s", code, body)
	}
}

// Cloudflare's public test secrets: always pass, always fail, token already
// spent. With them, tests may call the real siteverify.
const (
	passSec  = "1x0000000000000000000000000000000AA"
	failSec  = "2x0000000000000000000000000000000AA"
	spentSec = "3x0000000000000000000000000000000AA"
)

// cloudflare starts a site that checks with the real siteverify, with secret
// (a public test one) and extra env; it skips the test when offline.
func cloudflare(t *testing.T, secret string, env ...string) *site {
	t.Helper()
	if _, err := net.LookupHost("challenges.cloudflare.com"); err != nil {
		t.Skip("offline:", err)
	}
	return start(t, false, append([]string{"TURNSTILE_SITE_KEY=" + testKey, "TURNSTILE_SECRET=" + secret,
		"TURNSTILE_HOSTNAMES=example.com", "TURNSTILE_ALLOW_TEST_KEY=true"}, env...)...)
}

// The real siteverify's answers pass the strict reading: the pass secret
// passes, the others are rejections, not unusable answers.
func TestTurnstileCloudflare(t *testing.T) {
	for secret, want := range map[string]int{passSec: 200, failSec: 403, spentSec: 403} {
		s := cloudflare(t, secret)
		if code, body := verify(t, s, "XXXX.DUMMY.TOKEN.XXXX", "login"); code != want {
			t.Errorf("%.2s: %d %s, want %d", secret, code, body, want)
		}
	}
}

// TURNSTILE_ENDPOINT is no setting: with it pointing at a fake that rejects
// everything, the check still goes to Cloudflare and passes.
func TestTurnstileEndpointNotFromEnv(t *testing.T) {
	sv := newSiteverify(t, `{"success":false,"error-codes":["fake"]}`)
	s := cloudflare(t, passSec, "TURNSTILE_ENDPOINT="+sv.URL)
	if code, body := verify(t, s, "XXXX.DUMMY.TOKEN.XXXX", "login"); code != 200 {
		t.Errorf("%d %s, want 200 from Cloudflare", code, body)
	}
	sv.with(func(sv *siteverify) {
		if sv.calls != 0 {
			t.Errorf("TURNSTILE_ENDPOINT got %d calls", sv.calls)
		}
	})
}

func TestTurnstileConfig(t *testing.T) {
	startFails(t, "", "turnstile", "TURNSTILE_SECRET="+realSec) // no hostnames
	if _, rec := startFails(t, "", "turnstile", "TURNSTILE_SITE_KEY="+realKey, "TURNSTILE_SECRET="+realSec,
		"TURNSTILE_HOSTNAMES=site.example", "TURNSTILE_TIMEOUT=-1s"); rec.Str("err") != "turnstile: Timeout is negative" {
		t.Errorf("negative timeout: %v", rec)
	}
	if resp, _ := start(t, false).post(t, "/turnstile", url.Values{"token": {"x"}}); resp.StatusCode != 404 {
		t.Errorf("turnstile off: %d, want 404", resp.StatusCode)
	}
}
