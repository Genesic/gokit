// Package hashid turns database IDs into short strings and back
// (github.com/speps/go-hashids, default alphabet, no minimum length). It gives
// the same strings as go-hashids v2.0.0+incompatible with the same salt, so
// links already made with it keep working.
//
//	ids := hashid.New(cfg.HashSalt)
//	s, err := ids.Encode(42)
//	id, err := ids.Decode(s) // ErrInvalid unless s is what Encode gives for one ID
//
// It hides IDs from casual eyes; it is not encryption.
package hashid

import (
	"errors"
	"math"

	"github.com/speps/go-hashids/v2"
)

// ErrInvalid is returned by Decode for a string Encode would not give.
var ErrInvalid = errors.New("hashid: invalid id")

// Codec encodes and decodes with one salt. It is safe for concurrent use.
type Codec struct {
	h      *hashids.HashID
	maxLen int // of the longest string Encode gives
}

// New returns a Codec for salt.
func New(salt string) *Codec {
	d := hashids.NewData()
	d.Salt = salt
	h, err := hashids.NewWithData(d)
	if err != nil {
		panic(err) // only a bad alphabet fails, and the default one is fixed
	}
	longest, _ := h.EncodeInt64([]int64{math.MaxInt64})
	return &Codec{h: h, maxLen: len(longest)}
}

// Encode returns the string for id, which must not be negative.
func (c *Codec) Encode(id int64) (string, error) {
	return c.h.EncodeInt64([]int64{id})
}

// Decode returns the ID s stands for, if s is exactly what Encode gives for
// it. So a string holding several numbers is refused (one ID would otherwise
// have many strings, and many cache entries), as is one in other letter case.
// A string longer than any Encode gives is refused before decoding, whose
// work grows with the length.
func (c *Codec) Decode(s string) (int64, error) {
	if len(s) == 0 || len(s) > c.maxLen {
		return 0, ErrInvalid
	}
	ns, err := c.h.DecodeInt64WithError(s)
	if err != nil || len(ns) == 0 {
		return 0, ErrInvalid
	}
	if back, err := c.Encode(ns[0]); err != nil || back != s {
		return 0, ErrInvalid
	}
	return ns[0], nil
}
