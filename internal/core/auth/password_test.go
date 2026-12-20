package auth

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
)

func TestPasswordHashAndVerify(t *testing.T) {
	const password = "correct-horse-battery-staple"
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=2,p=2$") {
		t.Errorf("hash %q does not use the expected argon2id parameters", hash)
	}
	if strings.Contains(hash, password) {
		t.Fatal("hash contains the plaintext password")
	}

	ok, err := VerifyPassword(hash, password)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword(correct) = %v, %v; want true, nil", ok, err)
	}
	ok, err = VerifyPassword(hash, password+"x")
	if err != nil || ok {
		t.Fatalf("VerifyPassword(wrong) = %v, %v; want false, nil", ok, err)
	}

	// A second hash of the same password must use a fresh salt.
	hash2, err := HashPassword(password)
	if err != nil {
		t.Fatalf("second HashPassword: %v", err)
	}
	if hash == hash2 {
		t.Error("two hashes of the same password are identical; salt is not random")
	}
}

func TestPasswordRejectsShortAndMalformed(t *testing.T) {
	if _, err := HashPassword("short"); !errors.Is(err, ErrPasswordTooShort) {
		t.Errorf("HashPassword(short) error = %v, want ErrPasswordTooShort", err)
	}
	if _, err := HashPassword(strings.Repeat("a", MinPasswordLen)); err != nil {
		t.Errorf("HashPassword(min length) error = %v, want nil", err)
	}

	for _, bad := range []string{"", "plain", "$argon2i$v=19$m=65536,t=2,p=2$c2FsdA$aGFzaA", "$argon2id$v=19$bad$c2FsdA$aGFzaA"} {
		if ok, err := VerifyPassword(bad, "whatever-long-password"); err == nil || ok {
			t.Errorf("VerifyPassword(%q) = %v, %v; want false with an error", bad, ok, err)
		}
	}
}

func TestNewTokenIsRandomAndHashed(t *testing.T) {
	plain, hash, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	if len(plain) < 40 {
		t.Errorf("token %q is too short", plain)
	}
	sum := sha256.Sum256([]byte(plain))
	if !bytes.Equal(hash, sum[:]) {
		t.Error("stored hash is not SHA-256 of the plaintext token")
	}

	plain2, hash2, err := NewToken()
	if err != nil {
		t.Fatalf("second NewToken: %v", err)
	}
	if plain == plain2 || bytes.Equal(hash, hash2) {
		t.Error("two tokens are not unique")
	}
}
