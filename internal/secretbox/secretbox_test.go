package secretbox

import (
	"errors"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	b, err := New(strings.Repeat("s", 32), "flickr")
	if err != nil {
		t.Fatal(err)
	}
	s1, s2 := b.Seal("token"), b.Seal("token")
	if s1 == s2 || strings.Contains(s1, "token") {
		t.Fatalf("sealed values must be random and opaque: %q %q", s1, s2)
	}
	if got, err := b.Open(s1); err != nil || got != "token" {
		t.Fatalf("Open = %q, %v", got, err)
	}
	other, _ := New(strings.Repeat("x", 32), "flickr")
	if _, err := other.Open(s1); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("other secret: %v", err)
	}
	purpose, _ := New(strings.Repeat("s", 32), "other")
	if _, err := purpose.Open(s1); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("other purpose: %v", err)
	}
	if _, err := b.Open(s1[:len(s1)-2] + "AA"); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("tampered: %v", err)
	}
}
