// Package password hashes passwords with bcrypt for storage.
//
//	h, err := password.Hash(pw) // ErrTooLong past 72 bytes
//	ok := password.Compare(h, pw)
//
// bcrypt is slow on purpose, so limit how often a client may try.
package password

import "golang.org/x/crypto/bcrypt"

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

// IsHash reports whether s is a bcrypt hash, as when telling stored hashes
// from older values that a site still has to convert.
func IsHash(s string) bool {
	_, err := bcrypt.Cost([]byte(s))
	return err == nil
}
