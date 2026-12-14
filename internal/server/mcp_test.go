package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

// mcpPost отправляет JSON-RPC-запрос на /mcp с заданными заголовками.
func mcpPost(t *testing.T, tsURL, body string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, tsURL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hdr["Content-Type"]; !ok {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

const mcpPing = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

func mcpTokenHash(t *testing.T, token string) string {
	t.Helper()
	h, err := config.HashPassword(token, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestMCPDisabled(t *testing.T) {
	f := newFixture(t, "")
	resp, body := mcpPost(t, f.ts.URL, mcpPing, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled /mcp = %d %s", resp.StatusCode, body)
	}
}

func TestMCPAnonymousLoopback(t *testing.T) {
	f := newFixture(t, "\nmcp:\n  enabled: true\n")
	// /mcp вне CSRF: заголовок X-Regpanel-Request не нужен.
	resp, body := mcpPost(t, f.ts.URL, mcpPing, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ping = %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"result"`) {
		t.Fatalf("ping body = %s", body)
	}
	// GET не поддерживается.
	resp, _ = http.Get(f.ts.URL + "/mcp")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp = %d", resp.StatusCode)
	}
}

func TestMCPOriginMismatch(t *testing.T) {
	f := newFixture(t, "\nmcp:\n  enabled: true\n")
	resp, _ := mcpPost(t, f.ts.URL, mcpPing, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin = %d", resp.StatusCode)
	}
	resp, _ = mcpPost(t, f.ts.URL, mcpPing, map[string]string{"Origin": f.ts.URL})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin = %d", resp.StatusCode)
	}
}

func TestMCPBearer(t *testing.T) {
	hash := mcpTokenHash(t, "s3cret")
	f := newFixture(t, "\nmcp:\n  enabled: true\n  auth:\n    tokens:\n    - name: agent\n      tokenHash: "+hash+"\n")
	resp, _ := mcpPost(t, f.ts.URL, mcpPing, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d", resp.StatusCode)
	}
	resp, _ = mcpPost(t, f.ts.URL, mcpPing, map[string]string{"Authorization": "Bearer wrong"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", resp.StatusCode)
	}
	resp, body := mcpPost(t, f.ts.URL, mcpPing, map[string]string{"Authorization": "Bearer s3cret"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token = %d %s", resp.StatusCode, body)
	}
}

func TestMCPBasicInherited(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	t.Cleanup(fr.Close)
	l := loadCfg(t, "server:\n  auth:\n    basic:\n      enabled: true\n      users:\n      - username: admin\n        password: pw\n"+
		"registries:\n"+regYAML(fr, "main")+"mcp:\n  enabled: true\n")
	srv, err := New(l, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	// Без учётных данных — 401 с Basic-challenge.
	resp, _ := mcpPost(t, ts.URL, mcpPing, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(got, "Basic") {
		t.Fatalf("challenge = %q", got)
	}
	// Basic панели принимается MCP-эндпоинтом.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(mcpPing))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "pw")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("basic auth = %d", resp.StatusCode)
	}
}

func TestMCPHotReload(t *testing.T) {
	f := newFixture(t, "\nmcp:\n  enabled: true\n")
	if resp, _ := mcpPost(t, f.ts.URL, mcpPing, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("enabled /mcp = %d", resp.StatusCode)
	}
	// Выключаем MCP на лету — эндпоинт пропадает.
	off := loadCfg(t, "registries:\n"+regYAML(f.fr, "main"))
	if err := f.srv.Apply(off); err != nil {
		t.Fatal(err)
	}
	if resp, _ := mcpPost(t, f.ts.URL, mcpPing, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled after reload = %d", resp.StatusCode)
	}
	// И обратно.
	if err := f.srv.Apply(loadCfg(t, "registries:\n"+regYAML(f.fr, "main")+"\nmcp:\n  enabled: true\n")); err != nil {
		t.Fatal(err)
	}
	if resp, _ := mcpPost(t, f.ts.URL, mcpPing, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("re-enabled /mcp = %d", resp.StatusCode)
	}
}
