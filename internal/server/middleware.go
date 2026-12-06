package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alekseybb197/regpanel/internal/config"
)

// --- Basic auth ---------------------------------------------------------------

type credential struct {
	plain [32]byte // sha256 открытого пароля (сравнение за постоянное время)
	hash  *config.PasswordHash
}

type basicAuth struct {
	realm string
	users map[string]credential
	// cache — успешные PBKDF2-проверки (ключ — sha256 от user+pass), чтобы не тратить
	// ~100мс CPU на каждый запрос браузера.
	cache sync.Map
	dummy *config.PasswordHash
}

const authCacheTTL = 5 * time.Minute

func newBasicAuth(c config.BasicAuth) (*basicAuth, error) {
	a := &basicAuth{realm: c.Realm, users: map[string]credential{}}
	for _, u := range c.Users {
		var cr credential
		if u.PasswordHash != "" {
			h, err := config.ParsePasswordHash(u.PasswordHash)
			if err != nil {
				return nil, fmt.Errorf("user %s: %w", u.Username, err)
			}
			cr.hash = h
			if a.dummy == nil {
				a.dummy = h
			}
		} else {
			cr.plain = sha256.Sum256([]byte(u.Password))
		}
		a.users[u.Username] = cr
	}
	return a, nil
}

func (a *basicAuth) verify(user, pass string) bool {
	cr, ok := a.users[user]
	if !ok {
		// Выравниваем время ответа для несуществующего пользователя.
		if a.dummy != nil {
			a.dummy.Verify(pass)
		}
		p := sha256.Sum256([]byte(pass))
		_ = subtle.ConstantTimeCompare(p[:], make([]byte, 32))
		return false
	}
	if cr.hash == nil {
		p := sha256.Sum256([]byte(pass))
		return subtle.ConstantTimeCompare(p[:], cr.plain[:]) == 1
	}
	key := sha256.Sum256([]byte(user + "\x00" + pass))
	k := hex.EncodeToString(key[:])
	if exp, ok := a.cache.Load(k); ok && time.Now().Before(exp.(time.Time)) {
		return true
	}
	if !cr.hash.Verify(pass) {
		return false
	}
	a.cache.Store(k, time.Now().Add(authCacheTTL))
	return true
}

// --- ограничение неудачных попыток входа ---------------------------------------

type failLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string]*failEntry
}

type failEntry struct {
	n     int
	start time.Time
}

func newFailLimiter(max int, window time.Duration) *failLimiter {
	return &failLimiter{max: max, window: window, hits: map[string]*failEntry{}}
}

// blocked возвращает оставшееся время блокировки.
func (l *failLimiter) blocked(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.hits[ip]
	if !ok {
		return 0
	}
	if rest := l.window - time.Since(e.start); rest > 0 && e.n >= l.max {
		return rest
	}
	if time.Since(e.start) > l.window {
		delete(l.hits, ip)
	}
	return 0
}

func (l *failLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.hits) > 10000 {
		for k, e := range l.hits {
			if now.Sub(e.start) > l.window {
				delete(l.hits, k)
			}
		}
	}
	e, ok := l.hits[ip]
	if !ok || now.Sub(e.start) > l.window {
		l.hits[ip] = &failEntry{n: 1, start: now}
		return
	}
	e.n++
}

func (l *failLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.hits, ip)
	l.mu.Unlock()
}

func (s *Server) clientIP(r *http.Request) string {
	if s.st.Load().cfg.Server.TrustProxyHeaders {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			ip, _, _ := strings.Cut(xff, ",")
			return strings.TrimSpace(ip)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// --- цепочка middleware --------------------------------------------------------

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Flush — поддержка потоковой передачи.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap — для http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					s.log.Warn("request aborted", "method", r.Method, "path", r.URL.Path, "bytes", sw.bytes)
					panic(rec)
				}
				s.log.Error("panic in handler", "panic", rec, "path", r.URL.Path)
				if sw.status == 0 {
					http.Error(sw, "internal error", http.StatusInternalServerError)
				}
			}
			if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
				return
			}
			s.log.Debug("http request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
				"bytes", sw.bytes, "duration", time.Since(start).Round(time.Millisecond), "remote", s.clientIP(r))
		}()
		next.ServeHTTP(sw, r)
	})
}

const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := s.st.Load()
		// Пробы для оркестратора доступны без аутентификации и ничего не раскрывают.
		if st.auth == nil || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		ip := s.clientIP(r)
		if rest := s.limiter.blocked(ip); rest > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(rest.Seconds())+1))
			http.Error(w, "too many failed login attempts", http.StatusTooManyRequests)
			return
		}
		user, pass, ok := r.BasicAuth()
		if ok && st.auth.verify(user, pass) {
			s.limiter.reset(ip)
			next.ServeHTTP(w, r)
			return
		}
		if ok {
			s.limiter.fail(ip)
			s.log.Warn("authentication failed", "user", user, "remote", ip)
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm=%q, charset="UTF-8"`, st.auth.realm))
		http.Error(w, "authentication required", http.StatusUnauthorized)
	})
}

// csrfHeader — обязательный заголовок для изменяющих запросов. Нестандартный заголовок
// нельзя отправить кросс-доменно без CORS preflight, который сервер не разрешает.
const csrfHeader = "X-Regpanel-Request"

func withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get(csrfHeader) != "1" {
			writeError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			writeError(w, http.StatusForbidden, "cross-site request rejected")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host != r.Host {
				writeError(w, http.StatusForbidden, "origin mismatch")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
