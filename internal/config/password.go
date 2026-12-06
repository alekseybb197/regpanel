package config

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Формат хеша: pbkdf2-sha256$<iterations>$<salt base64>$<key base64>
const (
	hashPrefix        = "pbkdf2-sha256"
	DefaultIterations = 600_000 // рекомендация OWASP 2023 для PBKDF2-HMAC-SHA256
	minIterations     = 100_000
	keyLen            = 32
)

// PasswordHash — разобранный PBKDF2-хеш.
type PasswordHash struct {
	Iterations int
	Salt       []byte
	Key        []byte
}

// HashPassword создаёт хеш пароля со случайной солью.
func HashPassword(password string, iterations int) (string, error) {
	if iterations == 0 {
		iterations = DefaultIterations
	}
	if iterations < minIterations {
		return "", fmt.Errorf("iterations must be >= %d", minIterations)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, keyLen)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("%s$%d$%s$%s", hashPrefix, iterations, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// ParsePasswordHash разбирает строку хеша.
func ParsePasswordHash(s string) (*PasswordHash, error) {
	parts := strings.Split(s, "$")
	if len(parts) != 4 || parts[0] != hashPrefix {
		return nil, errors.New("expected format pbkdf2-sha256$<iterations>$<salt>$<key>")
	}
	it, err := strconv.Atoi(parts[1])
	if err != nil || it < minIterations || it > 10_000_000 {
		return nil, fmt.Errorf("iterations must be in %d..10000000", minIterations)
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return nil, errors.New("invalid salt")
	}
	key, err := enc.DecodeString(parts[3])
	if err != nil || len(key) < 16 {
		return nil, errors.New("invalid key")
	}
	return &PasswordHash{Iterations: it, Salt: salt, Key: key}, nil
}

// Verify проверяет пароль за постоянное время.
func (h *PasswordHash) Verify(password string) bool {
	key, err := pbkdf2.Key(sha256.New, password, h.Salt, h.Iterations, len(h.Key))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(key, h.Key) == 1
}
