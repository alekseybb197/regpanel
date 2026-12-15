package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alekseybb197/regpanel/internal/config"
)

func bearerEnv(t *testing.T, cfg config.MCP, basic func(string, string) bool, allowAnon bool) (*fakeEnv, *httptest.Server) {
	t.Helper()
	e := newEnv(t)
	h, err := NewHTTPHandler(e.srv, cfg, nil, basic, allowAnon)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return e, ts
}

func hashToken(t *testing.T, token string) string {
	t.Helper()
	h, err := config.HashPassword(token, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHTTPNoAuthLoopback(t *testing.T) {
	_, ts := bearerEnv(t, config.MCP{}, nil, true)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	resp, err := http.Post(ts.URL, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out Response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Error != nil {
		t.Fatalf("error = %v", out.Error)
	}
}

func TestHTTPRequiresBearer(t *testing.T) {
	cfg := config.MCP{Auth: config.MCPAuth{Tokens: []config.MCPToken{{Name: "agent", TokenHash: hashToken(t, "s3cret")}}}}
	_, ts := bearerEnv(t, cfg, nil, false)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	resp, _ := http.Post(ts.URL, "application/json", strings.NewReader(body))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer wrong")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token status = %d", resp.StatusCode)
	}
}

func TestHTTPBasicFallback(t *testing.T) {
	cfg := config.MCP{}
	_, ts := bearerEnv(t, cfg, func(u, p string) bool { return u == "admin" && p == "pw" }, false)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	resp, _ := http.Post(ts.URL, "application/json", strings.NewReader(body))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.SetBasicAuth("admin", "pw")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("basic status = %d", resp.StatusCode)
	}
}

func TestHTTPOriginMismatch(t *testing.T) {
	_, ts := bearerEnv(t, config.MCP{}, nil, true)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.Header.Set("Origin", "https://evil.example")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d", resp.StatusCode)
	}
	// Origin совпадает с Host — разрешено.
	req, _ = http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.Header.Set("Origin", ts.URL)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin status = %d", resp.StatusCode)
	}
}

func TestHTTPMethodsAndNotifications(t *testing.T) {
	_, ts := bearerEnv(t, config.MCP{}, nil, true)
	resp, _ := http.Get(ts.URL)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", resp.StatusCode)
	}
	body := `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	resp, _ = http.Post(ts.URL, "application/json", strings.NewReader(body))
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d", resp.StatusCode)
	}
}

func TestHTTPBadJSON(t *testing.T) {
	_, ts := bearerEnv(t, config.MCP{}, nil, true)
	resp, err := http.Post(ts.URL, "application/json", strings.NewReader(`{`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out Response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Error == nil || out.Error.Code != CodeParseError {
		t.Fatalf("bad json = %+v", out)
	}
}

func TestHTTPLimiter(t *testing.T) {
	cfg := config.MCP{Auth: config.MCPAuth{Tokens: []config.MCPToken{{Name: "agent", TokenHash: hashToken(t, "right")}}}}
	_, ts := bearerEnv(t, cfg, nil, false)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	last := 0
	for range 12 {
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer wrong")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after failures status = %d, want 429", last)
	}
}
