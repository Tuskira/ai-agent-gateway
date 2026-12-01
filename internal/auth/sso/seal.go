package sso

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// Sealer encrypts login state into a cookie value with a key derived from
// the gateway master key (HKDF-SHA256 with a per-use info string, so the
// key is never the master key itself and differs per protocol). Any
// replica holding the same master key can open what another sealed.
type Sealer struct {
	aead cipher.AEAD
}

// NewSealer derives the sealing key from masterKey (at least 32 bytes)
// with info as the HKDF info string.
func NewSealer(masterKey []byte, info string) (*Sealer, error) {
	if len(masterKey) < 32 {
		return nil, errors.New("master key must be at least 32 bytes")
	}
	key, err := hkdf.Key(sha256.New, masterKey, nil, info, 32)
	if err != nil {
		return nil, fmt.Errorf("derive login-state key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: gcm}, nil
}

// Seal JSON-encodes v and encrypts it with AES-256-GCM; the cookie name is
// the additional data, so a value minted for one name does not open under
// another.
func (s *Sealer) Seal(v any, cookieName string) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := s.aead.Seal(nonce, nonce, plain, []byte(cookieName))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

// Open reverses Seal into v.
func (s *Sealer) Open(value, cookieName string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return err
	}
	n := s.aead.NonceSize()
	if len(raw) < n {
		return errors.New("short value")
	}
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], []byte(cookieName))
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, v)
}

// RandomString is 32 random bytes, base64url without padding (43 chars).
func RandomString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
