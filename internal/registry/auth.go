package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Challenge — разобранный заголовок WWW-Authenticate.
type Challenge struct {
	Scheme string
	Params map[string]string
}

// ParseChallenges разбирает WWW-Authenticate (RFC 7235), включая несколько схем
// и параметры в кавычках с экранированием.
func ParseChallenges(h string) []Challenge {
	var out []Challenge
	s := h
	for {
		s = strings.TrimLeft(s, " ,")
		if s == "" {
			return out
		}
		// схема
		i := strings.IndexAny(s, " ,")
		if i < 0 {
			out = append(out, Challenge{Scheme: strings.ToLower(s), Params: map[string]string{}})
			return out
		}
		ch := Challenge{Scheme: strings.ToLower(s[:i]), Params: map[string]string{}}
		s = s[i:]
		// параметры key=value через запятую, пока не встретим новую схему (токен без '=')
		for {
			s = strings.TrimLeft(s, " ,")
			eq := strings.IndexByte(s, '=')
			sp := strings.IndexAny(s, " ,")
			if eq < 0 || (sp >= 0 && sp < eq) {
				break
			}
			key := strings.ToLower(strings.TrimSpace(s[:eq]))
			s = strings.TrimLeft(s[eq+1:], " ")
			var val string
			if strings.HasPrefix(s, `"`) {
				var b strings.Builder
				j := 1
				for ; j < len(s); j++ {
					if s[j] == '\\' && j+1 < len(s) {
						j++
						b.WriteByte(s[j])
						continue
					}
					if s[j] == '"' {
						break
					}
					b.WriteByte(s[j])
				}
				val = b.String()
				if j < len(s) {
					j++
				}
				s = s[j:]
			} else {
				k := strings.IndexByte(s, ',')
				if k < 0 {
					k = len(s)
				}
				val = strings.TrimSpace(s[:k])
				s = s[k:]
			}
			ch.Params[key] = val
		}
		out = append(out, ch)
	}
}

// Scopes для токенов.
func scopeCatalog() string           { return "registry:catalog:*" }
func scopePull(repo string) string   { return "repository:" + repo + ":pull" }
func scopePush(repo string) string   { return "repository:" + repo + ":pull,push" }
func scopeDelete(repo string) string { return "repository:" + repo + ":pull,delete" }

type cachedToken struct {
	token   string
	expires time.Time
}

// authenticator хранит учётные данные, выбранную схему и кеш токенов по scope.
type authenticator struct {
	username, password string
	staticToken        string

	mu     sync.Mutex
	scheme string // "", "basic", "bearer"
	tokens map[string]cachedToken
}

func newAuthenticator(username, password, token string) *authenticator {
	return &authenticator{username: username, password: password, staticToken: token, tokens: map[string]cachedToken{}}
}

// apply добавляет заголовок Authorization по уже известной схеме. Возвращает
// true, если запрос ушёл с учётными данными: от этого зависит, имеет ли смысл
// повтор после 401 (если креды уже были отправлены и отвергнуты — нет).
func (a *authenticator) apply(req *http.Request, scope string) bool {
	if a.staticToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.staticToken)
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch a.scheme {
	case "basic":
		req.SetBasicAuth(a.username, a.password)
		return true
	case "bearer":
		if t, ok := a.tokens[scope]; ok && time.Now().Before(t.expires) {
			req.Header.Set("Authorization", "Bearer "+t.token)
			return true
		}
	}
	return false
}

// handleChallenge обрабатывает 401: выбирает схему и при необходимости получает токен.
// authSent — уходил ли отвергнутый запрос с учётными данными. Возвращает true,
// если запрос стоит повторить.
func (a *authenticator) handleChallenge(ctx context.Context, hc *http.Client, resp *http.Response, scope string, authSent bool) (bool, error) {
	if a.staticToken != "" {
		return false, nil
	}
	chs := ParseChallenges(strings.Join(resp.Header.Values("WWW-Authenticate"), ", "))
	for _, ch := range chs {
		switch ch.Scheme {
		case "bearer":
			if err := a.fetchToken(ctx, hc, ch.Params, scope); err != nil {
				return false, err
			}
			return true, nil
		case "basic":
			if a.username == "" {
				return false, nil
			}
			a.mu.Lock()
			a.scheme = "basic"
			a.mu.Unlock()
			// Basic-креды детерминированы: если они уже были отправлены и
			// отвергнуты — повтор бессмысленен (иначе цикл на неверном пароле).
			// Отсутствие заголовка в отвергнутом запросе — повод повторить,
			// даже если схему параллельно выставил другой запрос.
			return !authSent, nil
		}
	}
	return false, nil
}

type tokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

func (a *authenticator) fetchToken(ctx context.Context, hc *http.Client, params map[string]string, scope string) error {
	realm := params["realm"]
	ru, err := url.Parse(realm)
	if err != nil || (ru.Scheme != "https" && ru.Scheme != "http") || ru.Host == "" {
		return fmt.Errorf("invalid bearer realm %q", realm)
	}
	q := ru.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	// Сервер может прислать собственный scope (например, при недостатке прав) — используем
	// запрошенный, т.к. он соответствует операции.
	if scope != "" {
		q.Set("scope", scope)
	} else if s := params["scope"]; s != "" {
		q.Set("scope", s)
	}
	ru.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ru.String(), nil)
	if err != nil {
		return err
	}
	if a.username != "" {
		req.SetBasicAuth(a.username, a.password)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &Error{StatusCode: resp.StatusCode, Op: "token", Message: strings.TrimSpace(string(b))}
	}
	var tr tokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}
	tok := tr.Token
	if tok == "" {
		tok = tr.AccessToken
	}
	if tok == "" {
		return fmt.Errorf("token response has no token")
	}
	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl < 60*time.Second {
		ttl = 60 * time.Second // минимальный срок по спецификации token auth
	}
	a.mu.Lock()
	a.scheme = "bearer"
	// Обновляем за 10 секунд до истечения.
	a.tokens[scope] = cachedToken{token: tok, expires: time.Now().Add(ttl - 10*time.Second)}
	a.mu.Unlock()
	return nil
}
