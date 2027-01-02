package e2e

import (
	"net/url"
	"strings"
	"testing"
)

// Tokens made by reurl's secret.Encrypt (same made-up key and purpose) open,
// and their expires_time counts.
func TestSecretOpensReurlTokens(t *testing.T) {
	s := start(t, false)
	const valid = "b510809b10888abe93bb8c1a44d7350fee25a3b679b3ca97bc21287bae494481efc9c6e2b5eee8e92f02dc8971c317eae9c2c3f61cb25d3ecc3e97ce364d8cc593a663b8b4b50bdce47479"
	const expired = "418c88a79ab766b67f9b1cf8b62752fedf7cd50a6c62bd2afb319358a7e67c41e48391b785b3357a59eb51468ea66c32757ee7a531a33a54a0be31f5ce6add81810cb1a8d672af6d3372"
	if got := s.get(t, "/secret/e2e/open/"+valid); got != "reurl-made" {
		t.Errorf("reurl token: %q", got)
	}
	if resp, _ := s.do(t, "/secret/e2e/open/"+expired); resp.StatusCode != 410 {
		t.Errorf("expired reurl token: %d, want 410", resp.StatusCode)
	}
}

func TestSecretRoundTrip(t *testing.T) {
	s := start(t, false)
	tok := s.get(t, "/secret/e2e/seal?name=alice&ttl=1h")
	if got := s.get(t, "/secret/e2e/open/"+tok); got != "alice" {
		t.Errorf("open = %q", got)
	}
	if tok2 := s.get(t, "/secret/e2e/seal?name=alice&ttl=1h"); tok2 == tok {
		t.Error("two seals gave the same token: nonce not random")
	}
	if strings.Contains(tok, "alice") {
		t.Error("token shows the value")
	}
}

func TestSecretExpired(t *testing.T) {
	s := start(t, false)
	tok := s.get(t, "/secret/e2e/seal?name=alice&ttl=-1s")
	for _, q := range []string{"", "?ptr"} { // ptr: opened into a **claim
		if resp, body := s.do(t, "/secret/e2e/open/"+tok+q); resp.StatusCode != 410 {
			t.Errorf("expired%s: %d %q, want 410", q, resp.StatusCode, body)
		}
	}
	live := s.get(t, "/secret/e2e/seal?name=bob&ttl=1h")
	if got := s.get(t, "/secret/e2e/open/"+live+"?ptr"); got != "bob" {
		t.Errorf("into **claim: %q", got)
	}
}

// A token is refused under another purpose, another key, or altered at all.
func TestSecretInvalid(t *testing.T) {
	s := start(t, false)
	tok := s.get(t, "/secret/session/seal?name=alice&ttl=1h")
	flip := []byte(tok)
	flip[len(flip)-1] ^= 1 // still hex
	for name, path := range map[string]string{
		"other purpose": "/secret/reset/open/" + tok,
		"altered":       "/secret/session/open/" + string(flip),
		"truncated":     "/secret/session/open/" + tok[:len(tok)-2],
		"too short":     "/secret/session/open/00",
		"not hex":       "/secret/session/open/zz" + tok[2:],
		"upper case":    "/secret/session/open/" + strings.ToUpper(tok),
	} {
		if resp, body := s.do(t, path); resp.StatusCode != 403 {
			t.Errorf("%s: %d %q, want 403", name, resp.StatusCode, body)
		}
	}
	other := start(t, false, "SEAL_KEY="+strings.Repeat("ab", 32))
	if resp, _ := other.do(t, "/secret/session/open/"+tok); resp.StatusCode != 403 {
		t.Errorf("other key: %d, want 403", resp.StatusCode)
	}
}

// A bad key stops the site at startup, and the error does not show it.
func TestSecretBadKey(t *testing.T) {
	for _, key := range []string{"not-hex-key-material", "5ca1ab1e5ca1ab1e"} { // the second is 8 bytes
		s, _ := startFails(t, "", "secret", "SEAL_KEY="+key)
		for _, r := range append(s.errOut.Records(), s.out.Records()...) {
			for _, v := range r {
				if str, ok := v.(string); ok && strings.Contains(str, key) {
					t.Errorf("log shows the key: %v", r)
				}
			}
		}
	}
}

func TestPassword(t *testing.T) {
	s := start(t, false)
	_, h := s.post(t, "/password/hash", url.Values{"pw": {"correct horse"}})
	if !strings.HasPrefix(h, "$2a$10$") {
		t.Fatalf("hash = %q", h)
	}
	long := strings.Repeat("p", 72)
	_, hl := s.post(t, "/password/hash", url.Values{"pw": {long}})
	for pw, want := range map[string]string{long: "true", long + "x": "false"} { // bcrypt reads 72 bytes
		if _, got := s.post(t, "/password/check", url.Values{"hash": {hl}, "pw": {pw}}); got != want {
			t.Errorf("check %d bytes = %s, want %s", len(pw), got, want)
		}
	}
	for pw, want := range map[string]string{"correct horse": "true", "correct hors": "false", "": "false"} {
		if _, got := s.post(t, "/password/check", url.Values{"hash": {h}, "pw": {pw}}); got != want {
			t.Errorf("check %q = %s, want %s", pw, got, want)
		}
	}
	if _, got := s.post(t, "/password/check", url.Values{"hash": {"not a hash"}, "pw": {""}}); got != "false" {
		t.Errorf("bad hash: %s", got)
	}
	old := "$2$" + h[4:] // h without its minor version
	if _, got := s.post(t, "/password/check", url.Values{"hash": {old}, "pw": {"correct horse"}}); got != "true" {
		t.Fatalf("check $2$ hash = %s, want true", got)
	}
	for v, want := range map[string]string{
		h: "true", "correct horse": "false", "$2a$10$short": "false", "": "false",
		// What Compare cannot check: cut short, one too many, a stray
		// character (inside the hash, or as the $ after the cost).
		h[:59]: "false", h + "x": "false", h[:30] + "!" + h[31:]: "false", h[:6] + "x" + h[7:]: "false",
		// The old $2$ form, 59 characters, which Compare checks too.
		old: "true", old[:58]: "false", old + "x": "false", old[:5] + "x" + old[6:]: "false",
	} {
		if _, got := s.post(t, "/password/ishash", url.Values{"s": {v}}); got != want {
			t.Errorf("ishash %q = %s, want %s", v, got, want)
		}
	}
	if _, got := s.post(t, "/password/hash", url.Values{"pw": {strings.Repeat("a", 72)}}); !strings.HasPrefix(got, "$2a$") {
		t.Errorf("72 bytes: %q", got)
	}
	if resp, body := s.post(t, "/password/hash", url.Values{"pw": {strings.Repeat("a", 73)}}); resp.StatusCode != 400 {
		t.Errorf("73 bytes: %d %q, want 400", resp.StatusCode, body)
	}
}
