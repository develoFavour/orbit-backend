// Package auth implements passwords, opaque bearer tokens and session
// resolution (ADR-0004).
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/develoFavour/orbit-backend/internal/httpx"
)

const (
	// OWASP-recommended argon2id parameters for interactive logins.
	argonMemory  = 64 * 1024 // KiB (64 MiB)
	argonTime    = 2
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16

	// MinPasswordLen is enforced when a password is created.
	MinPasswordLen = 12
)

// ErrPasswordTooShort is returned by HashPassword for passwords below MinPasswordLen.
var ErrPasswordTooShort = errors.New("password too short")

// HashPassword returns an argon2id PHC-format hash:
//
//	$argon2id$v=19$m=65536,t=2,p=2$<salt>$<hash>
func HashPassword(password string) (string, error) {
	if len(password) < MinPasswordLen {
		return "", ErrPasswordTooShort
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword compares a plaintext password with an encoded hash in
// constant time. A malformed hash returns an error; a wrong password returns
// (false, nil).
func VerifyPassword(encoded, password string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("unsupported password hash format")
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, errors.New("unsupported argon2 version")
	}

	var memory, timeCost uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &timeCost, &threads); err != nil {
		return false, errors.New("malformed argon2 parameters")
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, errors.New("malformed salt")
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, errors.New("malformed hash")
	}

	actual := argon2.IDKey([]byte(password), salt, timeCost, memory, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

// PasswordValidationError converts a hashing error into the API error a
// handler should return. It keeps the validation rule in one place.
func PasswordValidationError(err error) *httpx.Error {
	if errors.Is(err, ErrPasswordTooShort) {
		return httpx.E(400, "WEAK_PASSWORD", "password must be at least "+strconv.Itoa(MinPasswordLen)+" characters")
	}
	return httpx.E(500, "INTERNAL", "internal server error")
}

// dummyHash is verified against when an account does not exist, so a failed
// login takes the same time whether the email is known or not.
var dummyHash = func() string {
	h, err := HashPassword("orbit-timing-equaliser-password")
	if err != nil {
		panic(err)
	}
	return h
}()
