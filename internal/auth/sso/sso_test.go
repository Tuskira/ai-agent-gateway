package sso_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
)

type sealed struct {
	A string `json:"a"`
	N int    `json:"n"`
}

func TestSealerRoundTripAndSeparation(t *testing.T) {
	key := bytes.Repeat([]byte{3}, 32)
	s, err := sso.NewSealer(key, "info one")
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Seal(sealed{A: "x", N: 7}, "cookie-a")
	if err != nil {
		t.Fatal(err)
	}
	var got sealed
	if err := s.Open(v, "cookie-a", &got); err != nil || got != (sealed{A: "x", N: 7}) {
		t.Fatalf("Open = %+v, %v", got, err)
	}
	// The cookie name is bound as additional data.
	if err := s.Open(v, "cookie-b", &got); err == nil {
		t.Error("a value sealed for cookie-a opened as cookie-b")
	}
	// Another HKDF info derives another key.
	other, _ := sso.NewSealer(key, "info two")
	if err := other.Open(v, "cookie-a", &got); err == nil {
		t.Error("a value sealed under one info opened under another")
	}
	// Tampering is detected.
	b := []byte(v)
	b[len(b)-2] ^= 1
	if err := s.Open(string(b), "cookie-a", &got); err == nil {
		t.Error("a tampered value opened")
	}
	if _, err := sso.NewSealer([]byte("short"), "x"); err == nil {
		t.Error("NewSealer accepted a short master key")
	}
}

func TestErrorUnwrapsAndFormats(t *testing.T) {
	inner := errors.New("boom")
	e := &sso.Error{Code: sso.CodeToken, Err: inner}
	if !errors.Is(e, inner) || e.Error() != "sso: token: boom" {
		t.Errorf("Error = %q, Is = %v", e.Error(), errors.Is(e, inner))
	}
	if f := sso.Fail(sso.CodeState, "n=%d", 3); f.Code != sso.CodeState || f.Err.Error() != "n=3" {
		t.Errorf("Fail = %+v", f)
	}
}

func TestRandomStringLength(t *testing.T) {
	a, _ := sso.RandomString()
	b, _ := sso.RandomString()
	if len(a) != 43 || a == b {
		t.Errorf("RandomString = %q, %q", a, b)
	}
}
