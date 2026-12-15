package mcp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/alekseybb197/regpanel/internal/config"
)

// bearerAuth проверяет Bearer-токены агентов. Хранятся только PBKDF2-хеши,
// успешные проверки кешируются (как в Basic-аутентификации панели), чтобы не
// тратить ~100 мс CPU на каждый запрос.
type bearerAuth struct {
	tokens map[string]*config.PasswordHash // имя токена → хеш
	cache  sync.Map                        // sha256(token) → time.Time
	dummy  *config.PasswordHash
}

const bearerCacheTTL = 5 * time.Minute

func newBearerAuth(tokens []config.MCPToken) (*bearerAuth, error) {
	a := &bearerAuth{tokens: make(map[string]*config.PasswordHash, len(tokens))}
	for _, t := range tokens {
		h, err := config.ParsePasswordHash(t.TokenHash)
		if err != nil {
			return nil, err
		}
		a.tokens[t.Name] = h
		if a.dummy == nil {
			a.dummy = h
		}
	}
	return a, nil
}

// verify возвращает имя токена или "".
func (a *bearerAuth) verify(token string) string {
	if token == "" {
		// Выравниваем время ответа для пустого токена.
		if a.dummy != nil {
			a.dummy.Verify("")
		}
		return ""
	}
	key := sha256.Sum256([]byte(token))
	k := hex.EncodeToString(key[:])
	if v, ok := a.cache.Load(k); ok {
		if it, alive := v.(cacheEntry); alive && time.Now().Before(it.exp) {
			return it.name
		}
	}
	name := ""
	for n, h := range a.tokens {
		if h.Verify(token) {
			name = n
			break
		}
	}
	if name != "" {
		a.cache.Store(k, cacheEntry{name: name, exp: time.Now().Add(bearerCacheTTL)})
	}
	return name
}

type cacheEntry struct {
	name string
	exp  time.Time
}

// constantTimeEqual — сравнение строк за постоянное время (для тестов и Origin).
func constantTimeEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// originAllowed проверяет Origin против Host (защита от DNS rebinding).
// Отсутствие Origin допустимо: не-браузерные клиенты его не присылают, а
// браузер кросс-доменный запрос без CORS-preflight отправить не может.
func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	host := origin
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	return constantTimeEqual(strings.ToLower(host), strings.ToLower(r.Host))
}
