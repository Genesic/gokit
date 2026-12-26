package hashid

import (
	"strings"
	"testing"
)

func FuzzDecode(f *testing.F) {
	c := New("gokit")
	for _, s := range []string{"", "Pb", "pb", "!!", "PbPb", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "é", "cfhistuCFHISTU"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		id, err := c.Decode(s)
		if err != nil {
			return
		}
		// whatever decodes must be what Encode gives for that ID
		if back, _ := c.Encode(id); back != s {
			t.Errorf("Decode(%q) = %d, but Encode(%d) = %q", s, id, id, back)
		}
	})
}

// A long string costs no decoding: its work would grow with the length.
func TestDecodeLongIsCheap(t *testing.T) {
	c := New("gokit")
	long := strings.Repeat("Ab3", 1<<18) // letters of the alphabet, not separators
	if allocs := testing.AllocsPerRun(5, func() { c.Decode(long) }); allocs > 1 {
		t.Errorf("Decode of 1 MiB: %v allocations", allocs)
	}
}
