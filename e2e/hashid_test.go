package e2e

import (
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
)

// Strings made by github.com/speps/go-hashids v2.0.0+incompatible, which the
// sites use, encode and decode the same: existing links keep working. (Made-up
// salts: a site's real salt must stay out of this public repo.)
func TestHashidCompatible(t *testing.T) {
	for salt, want := range map[string]map[string]string{
		"gokit-compat-a": {"1": "Pb", "12345": "PmPZ"},
		"gokit-compat-b": {"1": "Vl", "12345": "V63k"},
	} {
		s := start(t, false, "HASH_SALT="+salt)
		for id, enc := range want {
			if got := s.get(t, "/hashid/encode/"+id); got != enc {
				t.Errorf("%s: encode %s = %q, want %q", salt, id, got, enc)
			}
			if got := s.get(t, "/hashid/"+enc); got != id {
				t.Errorf("%s: decode %q = %q, want %s", salt, enc, got, id)
			}
		}
	}
}

func TestHashidRoundTrip(t *testing.T) {
	s := start(t, false)
	for _, id := range []int64{0, 7, 123456789, 1<<63 - 1} {
		enc := s.get(t, "/hashid/encode/"+strconv.FormatInt(id, 10))
		if got := s.get(t, "/hashid/"+enc); got != strconv.FormatInt(id, 10) {
			t.Errorf("%d -> %q -> %q", id, enc, got)
		}
	}
	if resp, _ := s.do(t, "/hashid/encode/-1"); resp.StatusCode != 400 {
		t.Errorf("encode -1: %d, want 400", resp.StatusCode)
	}
}

// Only what Encode gives for one ID decodes: not a string holding two IDs
// (it would be a second link for the first), another letter case, or noise.
func TestHashidInvalid(t *testing.T) {
	s := start(t, false) // salt gokit-e2e
	one := s.get(t, "/hashid/encode/1")
	const two = "aAc9" // [1, 2] with salt gokit-e2e
	for _, bad := range []string{two, swapCase(one), one + "x", "x", "!!"} {
		if resp, body := s.do(t, "/hashid/"+bad); resp.StatusCode != 404 {
			t.Errorf("%q: %d %q, want 404", bad, resp.StatusCode, body)
		}
	}
}

// Long strings are refused before any decoding, whose work grows with the
// length: a long /hashid/ path costs about what the same path elsewhere does
// (sending and logging it), not 0.4 s per MB more.
func TestHashidLongIsCheap(t *testing.T) {
	s := start(t, false)
	long := strings.Repeat("c", 400<<10)
	timeOf := func(path string) time.Duration {
		begin := time.Now()
		for range 10 {
			if resp, _ := s.do(t, path); resp.StatusCode != 404 {
				t.Fatalf("%.20s...: %d, want 404", path, resp.StatusCode)
			}
		}
		return time.Since(begin)
	}
	base := timeOf("/nosuchroute/" + long)
	got := timeOf("/hashid/" + long)
	t.Logf("10 long requests: hashid %v, elsewhere %v", got, base)
	if got > base*3/2+200*time.Millisecond {
		t.Errorf("10 long /hashid/ requests took %v, the same elsewhere %v", got, base)
	}
}

func swapCase(s string) string {
	return strings.Map(func(r rune) rune {
		if l := unicode.ToLower(r); l != r {
			return l
		}
		return unicode.ToUpper(r)
	}, s)
}
