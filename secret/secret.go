// Package secret seals a value into a token that only holders of the key can
// read or make: JSON, encrypted and authenticated with AES-GCM (random nonce),
// then hex. The purpose is authenticated too, so a token made for one use
// (a session) is refused by a Codec for another (a password reset), even with
// the same key.
//
// The format is reurl's secret.Encrypt, so its tokens, and values it stored
// sealed, open here with the same key and purpose.
//
//	c, err := secret.New(cfg.SecretKey, "session") // key: hex of 16, 24 or 32 random bytes
//	tok, err := c.Seal(claims)
//	err = c.Open(tok, &claims) // ErrInvalid, or ErrExpired for a value embedding Expires
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

var (
	// ErrInvalid is returned by Open for a token this Codec did not make.
	ErrInvalid = errors.New("secret: invalid token")
	// ErrExpired is returned by Open for a genuine token past its Expires.
	ErrExpired = errors.New("secret: token expired")
)

// Codec seals and opens tokens with one key and purpose. It is safe for
// concurrent use.
type Codec struct {
	aead    cipher.AEAD
	purpose []byte
}

// New returns a Codec. key is hex of 16, 24 or 32 bytes (AES-128, -192 or
// -256), from a secure random source; purpose names the tokens' use and must
// not be empty. The error never shows the key.
func New(key, purpose string) (*Codec, error) {
	if purpose == "" {
		return nil, errors.New("secret: empty purpose")
	}
	k, err := hex.DecodeString(key)
	if err != nil {
		return nil, errors.New("secret: key is not hex")
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, fmt.Errorf("secret: key is %d bytes, want 16, 24 or 32", len(k))
	}
	aead, err := cipher.NewGCMWithRandomNonce(block) // nonce, then sealed text
	if err != nil {
		return nil, err
	}
	return &Codec{aead: aead, purpose: []byte(purpose)}, nil
}

// Seal returns a token holding v as JSON.
func (c *Codec) Seal(v any) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("secret: %w", err)
	}
	return hex.EncodeToString(c.aead.Seal(nil, nil, plain, c.purpose)), nil
}

// Open reads into v the value tok holds. It returns ErrInvalid for a token
// not made by Seal with this key and purpose, or altered; and ErrExpired if v
// has an Expired method (as a value embedding Expires does) that reports true,
// through any number of pointers. A token is lowercase hex, as Seal writes it,
// so each has one spelling (a list of revoked tokens cannot be dodged).
func (c *Codec) Open(tok string, v any) error {
	if strings.ContainsAny(tok, "ABCDEF") {
		return ErrInvalid
	}
	raw, err := hex.DecodeString(tok)
	if err != nil {
		return ErrInvalid
	}
	plain, err := c.aead.Open(raw[:0], nil, raw, c.purpose)
	if err != nil {
		return ErrInvalid
	}
	if err := json.Unmarshal(plain, v); err != nil {
		return ErrInvalid
	}
	if expired(reflect.ValueOf(v)) {
		return ErrExpired
	}
	return nil
}

// expired looks for an Expired method on v and on what its pointers point to.
func expired(v reflect.Value) bool {
	for v.IsValid() {
		if e, ok := v.Interface().(interface{ Expired() bool }); ok {
			return e.Expired()
		}
		if v.Kind() != reflect.Pointer || v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	return false
}

// Expires, embedded in a sealed value, makes Open refuse it after a time.
// The JSON is reurl's ("expires_time", Unix seconds). Embed it: as a named
// field its Expired method is not the value's, and Open does not check it.
type Expires struct {
	ExpiresTime int64 `json:"expires_time"`
}

// ExpireIn sets the expiry d from now.
func (e *Expires) ExpireIn(d time.Duration) { e.ExpiresTime = time.Now().Add(d).Unix() }

// ExpiresAt returns the expiry.
func (e Expires) ExpiresAt() time.Time { return time.Unix(e.ExpiresTime, 0) }

// Expired reports whether the expiry has passed.
func (e Expires) Expired() bool { return time.Now().After(e.ExpiresAt()) }
