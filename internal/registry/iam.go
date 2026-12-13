package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// IAMOptions — учётные данные OpenStack Identity v3 для выпуска IAM-токена.
// Используются только провайдерским Container API (заголовок X-Auth-Token).
type IAMOptions struct {
	AuthURL  string // адрес выпуска токенов (identity/v3/auth/tokens)
	Username string
	Password string
	Domain   string // имя домена (аккаунта) — для пользователя и проекта
	Project  string // имя или id проекта, в scope которого выпускается токен
}

// iamToken — кешированный токен с моментом планового обновления.
type iamToken struct {
	value     string
	refreshAt time.Time
}

// iamSource выпускает и кеширует IAM-токены OpenStack. Безопасен для
// конкурентного использования: чтение — атомарно, выпуск сериализуется мьютексом.
type iamSource struct {
	opts    IAMOptions
	hc      *http.Client
	ua      string
	cur     atomic.Pointer[iamToken]
	mu      sync.Mutex
	now     func() time.Time // подменяется в тестах
	issuedN int              // счётчик выпусков (только для тестов, под mu)
}

func newIAMSource(o IAMOptions, hc *http.Client, ua string) *iamSource {
	return &iamSource{opts: o, hc: hc, ua: ua, now: time.Now}
}

// Token возвращает действующий токен: из кеша либо после выпуска нового.
func (s *iamSource) Token(ctx context.Context) (string, error) {
	if t := s.cur.Load(); t != nil && s.now().Before(t.refreshAt) {
		return t.value, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Пока ждали мьютекс, токен мог выпустить другой горутин.
	if t := s.cur.Load(); t != nil && s.now().Before(t.refreshAt) {
		return t.value, nil
	}
	value, refreshAt, err := s.authenticate(ctx)
	if err != nil {
		return "", err
	}
	s.cur.Store(&iamToken{value: value, refreshAt: refreshAt})
	return value, nil
}

// Invalidate сбрасывает кеш — следующий Token выпустит новый токен.
func (s *iamSource) Invalidate() { s.cur.Store(nil) }

type iamAuthRequest struct {
	Auth struct {
		Identity struct {
			Methods  []string `json:"methods"`
			Password struct {
				User struct {
					Name   string `json:"name"`
					Domain struct {
						Name string `json:"name"`
					} `json:"domain"`
					Password string `json:"password"`
				} `json:"user"`
			} `json:"password"`
		} `json:"identity"`
		Scope struct {
			Project struct {
				Name   string `json:"name,omitempty"`
				ID     string `json:"id,omitempty"`
				Domain struct {
					Name string `json:"name"`
				} `json:"domain"`
			} `json:"project"`
		} `json:"scope"`
	} `json:"auth"`
}

// authenticate выпускает токен POST-ом на authURL (password + project scope).
// Токен возвращается в заголовке X-Subject-Token; срок — из token.expires_at
// тела ответа, иначе 24 ч. Обновление планируется за 5 минут до истечения.
func (s *iamSource) authenticate(ctx context.Context) (string, time.Time, error) {
	var body iamAuthRequest
	body.Auth.Identity.Methods = []string{"password"}
	body.Auth.Identity.Password.User.Name = s.opts.Username
	body.Auth.Identity.Password.User.Domain.Name = s.opts.Domain
	body.Auth.Identity.Password.User.Password = s.opts.Password
	body.Auth.Scope.Project.Domain.Name = s.opts.Domain
	// Проект задаётся именем; uuid распознаём по форме и передаём как id.
	if isUUID(s.opts.Project) {
		body.Auth.Scope.Project.ID = s.opts.Project
	} else {
		body.Auth.Scope.Project.Name = s.opts.Project
	}
	raw, err := json.Marshal(&body)
	if err != nil {
		return "", time.Time{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.opts.AuthURL, bytes.NewReader(raw))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.ua != "" {
		req.Header.Set("User-Agent", s.ua)
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("iam token request: %w", err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusCreated {
		e := readError(resp, "iam token")
		return "", time.Time{}, fmt.Errorf("iam authentication: %v", e)
	}
	tok := resp.Header.Get("X-Subject-Token")
	if tok == "" {
		return "", time.Time{}, fmt.Errorf("iam authentication: response has no X-Subject-Token")
	}
	ttl := 24 * time.Hour
	var meta struct {
		Token struct {
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"token"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta) == nil && !meta.Token.ExpiresAt.IsZero() {
		ttl = time.Until(meta.Token.ExpiresAt)
	}
	if ttl < time.Minute {
		ttl = time.Minute
	}
	// Плановое обновление — за 5 минут до истечения; для коротких токенов —
	// на середине срока (но не чаще, чем раз в 10 секунд).
	refresh := ttl - 5*time.Minute
	if refresh < 0 {
		refresh = ttl / 2
	}
	if refresh < 10*time.Second {
		refresh = 10 * time.Second
	}
	s.issuedN++
	return tok, s.now().Add(refresh), nil
}

// isUUID — грубая проверка формы идентификатора проекта (8-4-4-4-12 hex).
func isUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
