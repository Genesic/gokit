// Package password hashes passwords with bcrypt for storage.
//
//	h, err := password.Hash(pw) // ErrTooLong past 72 bytes
//	ok := password.Compare(h, pw)
//
// bcrypt is slow on purpose, so limit how often a client may try.
package password

import (
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// ErrTooLong is returned by Hash for a password over 72 bytes, the most bcrypt
// reads: refused rather than cut short. (It is bcrypt.ErrPasswordTooLong.)
var ErrTooLong = bcrypt.ErrPasswordTooLong

// Hash returns the bcrypt hash of pw, or ErrTooLong.
func Hash(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(h), err
}

// Compare reports whether pw is the password hash was made from. A pw over 72
// bytes is never it (Hash refuses those), though bcrypt alone would match it
// on its first 72.
func Compare(hash, pw string) bool {
	return len(pw) <= 72 && bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// IsHash reports whether s is a whole bcrypt hash that Compare can check: 60
// characters (59 in the old $2$ form), none cut off or stray. A site checks one in its settings at
// startup with it, or tells stored hashes from older values to convert.
func IsHash(s string) bool {
	// $2a$10$ (or the old $2$10$), then 53 characters of salt and hash
	n := 7
	if len(s) > 2 && s[2] == '$' {
		n = 6
	}
	if len(s) != n+53 || s[n-1] != '$' {
		return false
	}
	if _, err := bcrypt.Cost([]byte(s)); err != nil {
		return false
	}
	return strings.Trim(s[n:], bcryptBase64) == ""
}

// bcryptBase64 is the alphabet of bcrypt's salt and hash.
const bcryptBase64 = "./ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
