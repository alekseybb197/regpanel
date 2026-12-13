package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// identityStub — фейк OpenStack Identity: выдаёт токены, считает выдачи.
type identityStub struct {
	mu     sync.Mutex
	issues int
	ttl    time.Duration // срок жизни выдаваемого токена (от now на сервере не зависит)
}

func (s *identityStub) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		auth, _ := body["auth"].(map[string]any)
		scope, _ := auth["scope"].(map[string]any)
		proj, _ := scope["project"].(map[string]any)
		if proj == nil {
			http.Error(w, "no project scope", http.StatusBadRequest)
			return
		}
		// scope по uuid → поле id, по имени → поле name
		if _, byID := proj["id"]; byID {
			if _, byName := proj["name"]; byName {
				http.Error(w, "project scope has both id and name", http.StatusBadRequest)
				return
			}
		} else if _, byName := proj["name"]; !byName {
			http.Error(w, "project scope has neither id nor name", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.issues++
		n := s.issues
		s.mu.Unlock()
		w.Header().Set("X-Subject-Token", "tok"+string(rune('0'+n)))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		exp := time.Now().Add(s.ttl)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": map[string]any{"expires_at": exp.Format(time.RFC3339)}})
	}
}

func newTestIAM(t *testing.T, ttl time.Duration) (*iamSource, *identityStub, *time.Time) {
	t.Helper()
	st := &identityStub{ttl: ttl}
	srv := httptest.NewServer(st.handler())
	t.Cleanup(srv.Close)
	s := newIAMSource(IAMOptions{AuthURL: srv.URL, Username: "u", Password: "p", Domain: "d", Project: "pr"}, srv.Client(), "test")
	now := time.Now()
	s.now = func() time.Time { return now }
	return s, st, &now
}

func TestIAMCachesToken(t *testing.T) {
	s, st, _ := newTestIAM(t, 24*time.Hour)
	ctx := context.Background()
	t1, err := s.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := s.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if t1 != t2 || st.issues != 1 {
		t.Fatalf("token cached: got %q/%q, issues=%d", t1, t2, st.issues)
	}
}

func TestIAMRefreshBeforeExpiry(t *testing.T) {
	s, st, now := newTestIAM(t, 24*time.Hour)
	ctx := context.Background()
	if _, err := s.Token(ctx); err != nil {
		t.Fatal(err)
	}
	// refreshAt = start + 24h - 5min: чуть раньше — кеш, позже — новый выпуск.
	*now = now.Add(24*time.Hour - 6*time.Minute)
	if _, err := s.Token(ctx); err != nil {
		t.Fatal(err)
	}
	if st.issues != 1 {
		t.Fatalf("token before refresh window must be cached, issues=%d", st.issues)
	}
	*now = now.Add(2 * time.Minute)
	tok, err := s.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.issues != 2 || tok != "tok2" {
		t.Fatalf("expected refresh, issues=%d tok=%q", st.issues, tok)
	}
}

func TestIAMInvalidate(t *testing.T) {
	s, st, _ := newTestIAM(t, 24*time.Hour)
	ctx := context.Background()
	if _, err := s.Token(ctx); err != nil {
		t.Fatal(err)
	}
	s.Invalidate()
	if _, err := s.Token(ctx); err != nil {
		t.Fatal(err)
	}
	if st.issues != 2 {
		t.Fatalf("Invalidate must force reissue, issues=%d", st.issues)
	}
}

func TestIAMShortTTLFloor(t *testing.T) {
	// TTL меньше минуты — не устаревает сразу: refresh на середине срока (30 с).
	s, st, now := newTestIAM(t, 10*time.Second)
	ctx := context.Background()
	first, err := s.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(20 * time.Second)
	second, err := s.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || st.issues != 1 {
		t.Fatalf("ttl floor broken: %q/%q issues=%d", first, second, st.issues)
	}
}

func TestIAMProjectUUIDScope(t *testing.T) {
	uuid := "01234567-89ab-cdef-0123-456789abcdef"
	s, st, _ := newTestIAM(t, time.Hour)
	s.opts.Project = uuid
	if _, err := s.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.issues != 1 {
		t.Fatalf("uuid project must be accepted by stub: issues=%d", st.issues)
	}
}

func TestIAMBadCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"invalid user"}}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	s := newIAMSource(IAMOptions{AuthURL: srv.URL, Username: "u", Password: "bad", Domain: "d", Project: "p"}, srv.Client(), "")
	if _, err := s.Token(context.Background()); err == nil {
		t.Fatal("expected auth error")
	}
}

func TestIAMConcurrent(t *testing.T) {
	s, st, _ := newTestIAM(t, 24*time.Hour)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Token(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if st.issues != 1 {
		t.Fatalf("20 concurrent Token() must issue once, got %d", st.issues)
	}
}

func TestIsUUID(t *testing.T) {
	good := []string{"01234567-89ab-cdef-0123-456789abcdef", "00000000-0000-0000-0000-000000000000"}
	bad := []string{"default", "", "0123456789ab-cdef-0123-456789abcdef", "z1234567-89ab-cdef-0123-456789abcdef", "01234567-89ab-cdef-0123-456789abcde"}
	for _, s := range good {
		if !isUUID(s) {
			t.Errorf("isUUID(%q) = false", s)
		}
	}
	for _, s := range bad {
		if isUUID(s) {
			t.Errorf("isUUID(%q) = true", s)
		}
	}
}
