package users

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// Iterations is PBKDF2-SHA256's work factor (OWASP 2023). Tests lower it.
var Iterations = 600_000

const hashScheme = "pbkdf2-sha256"

// HashPassword returns "pbkdf2-sha256$<iterations>$<salt>$<key>". The standard
// library's PBKDF2 avoids a new dependency for one function.
func HashPassword(password string) (string, error) {
	if len(password) < 8 || len(password) > 256 {
		return "", fmt.Errorf("password must be 8-256 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, Iterations, 32)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return strings.Join([]string{hashScheme, strconv.Itoa(Iterations), enc.EncodeToString(salt), enc.EncodeToString(key)}, "$"), nil
}

// CheckPassword reports whether password matches hash. An empty or malformed
// hash matches nothing.
func CheckPassword(hash, password string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != hashScheme {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// VerifyPassword reports whether password is login's current password.
func (s *Service) VerifyPassword(ctx context.Context, login, password string) bool {
	_, err := s.Authenticate(ctx, login, password)
	return err == nil
}
