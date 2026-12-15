package mcp

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// AuthLimiter ограничивает число неудачных попыток аутентификации с одного IP.
// Логика та же, что у Basic-аутентификации панели: после failLimit ошибок —
// блокировка на blockFor.
type AuthLimiter struct {
	failLimit int
	blockFor  time.Duration

	mu        sync.Mutex
	entries   map[string]*limitEntry
	lastSweep time.Time
}

type limitEntry struct {
	fails  int
	until  time.Time
	lastAt time.Time
}

func newAuthLimiter() *AuthLimiter {
	return &AuthLimiter{failLimit: 10, blockFor: time.Minute, entries: map[string]*limitEntry{}, lastSweep: time.Now()}
}

func (l *AuthLimiter) blocked(ip string) time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[ip]
	if !ok {
		return 0
	}
	if rest := time.Until(e.until); rest > 0 {
		return rest
	}
	return 0
}

func (l *AuthLimiter) fail(ip string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	e, ok := l.entries[ip]
	if !ok {
		e = &limitEntry{}
		l.entries[ip] = e
	}
	e.fails++
	e.lastAt = now
	if e.fails >= l.failLimit {
		e.until = now.Add(l.blockFor)
	}
	l.sweepLocked(now)
}

func (l *AuthLimiter) reset(ip string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, ip)
}

// sweepLocked удаляет записи, которые давно не обновлялись.
func (l *AuthLimiter) sweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for k, e := range l.entries {
		if now.Sub(e.lastAt) > 10*time.Minute && now.After(e.until) {
			delete(l.entries, k)
		}
	}
}

// clientIP извлекает адрес клиента. X-Forwarded-For не учитывается: для MCP
// лимит — грубая защита, а доверять заголовку без настройки proxy нельзя.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func restSeconds(d time.Duration) string {
	n := int(d.Seconds()) + 1
	if n < 1 {
		n = 1
	}
	return strconv.Itoa(n)
}
