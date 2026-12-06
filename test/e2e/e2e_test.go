//go:build e2e

// Стендовые (e2e) тесты против настоящего Docker Registry и запущенной панели.
// Запуск: test/stand/run.sh (поднимает стенд в docker compose) или вручную:
//
//	E2E_REGISTRY_URL=http://localhost:5000 go test -tags e2e -v ./test/e2e/
//
// Переменные окружения:
//
//	E2E_REGISTRY_URL                  реестр без аутентификации (обязательно)
//	E2E_AUTH_REGISTRY_URL             реестр с htpasswd (необязательно)
//	E2E_AUTH_USER, E2E_AUTH_PASSWORD  учётные данные к нему
//	E2E_PANEL_URL                     запущенная панель regpanel (необязательно)
//	E2E_PANEL_USER, E2E_PANEL_PASSWORD basic auth панели
//	E2E_PANEL_REGISTRY                имя реестра в конфигурации панели
//	E2E_PANEL_CONF_DIR                смонтированный в панель каталог conf.d (тест hot-reload)
package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alekseybb197/regpanel/internal/registry"
	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

func env(t *testing.T, key string, required bool) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" && required {
		t.Skipf("%s is not set", key)
	}
	return v
}

func suffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newClient(t *testing.T, urlEnv, userEnv, passEnv string) *registry.Client {
	t.Helper()
	c, err := registry.New(registry.Options{
		Name: "e2e", URL: env(t, urlEnv, true), Timeout: 30 * time.Second,
		Username: os.Getenv(userEnv), Password: os.Getenv(passEnv), PageSize: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("registry %s is not reachable: %v", c.URL(), err)
	}
	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return c
}

func TestE2ERegistryRoundtrip(t *testing.T) {
	open := newClient(t, "E2E_REGISTRY_URL", "", "")
	dir := t.TempDir()
	repo := "e2e/roundtrip-" + suffix()
	src := filepath.Join(dir, "docker.tar")
	if _, err := registrytest.BuildDockerArchive(src, "example/e2e:1", "amd64", 3); err != nil {
		t.Fatal(err)
	}
	res, err := open.ImportImage(ctx(t), src, registry.ImportOptions{Repository: repo, Tag: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("imported %s: %+v", repo, res)

	repos, err := open.Catalog(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(repos, repo) {
		t.Fatalf("catalog does not contain %s", repo)
	}
	tags, err := open.Tags(ctx(t), repo)
	if err != nil || !slices.Equal(tags, []string{"v1"}) {
		t.Fatalf("tags: %v %v", tags, err)
	}
	m, err := open.GetManifest(ctx(t), repo, "v1")
	if err != nil || m.Digest != res.Digest {
		t.Fatalf("manifest: %v", err)
	}
	if _, err := open.GetManifest(ctx(t), repo, res.Digest); err != nil {
		t.Fatalf("manifest by digest: %v", err)
	}

	exported := filepath.Join(dir, "export.tar")
	f, _ := os.Create(exported)
	er, err := open.ExportImage(ctx(t), repo, "v1", f, registry.ExportOptions{})
	f.Close()
	if err != nil || er.Digest != res.Digest || er.Layers != 3 {
		t.Fatalf("export: %+v %v", er, err)
	}

	// Перенос в реестр с аутентификацией: digest манифеста должен сохраниться.
	if os.Getenv("E2E_AUTH_REGISTRY_URL") == "" {
		t.Log("E2E_AUTH_REGISTRY_URL not set, skipping transfer to authenticated registry")
		return
	}
	authed := newClient(t, "E2E_AUTH_REGISTRY_URL", "E2E_AUTH_USER", "E2E_AUTH_PASSWORD")
	ir, err := authed.ImportImage(ctx(t), exported, registry.ImportOptions{Repository: repo, Tag: "copied"})
	if err != nil {
		t.Fatal(err)
	}
	if ir.Digest != res.Digest {
		t.Fatalf("digest changed during transfer: %s != %s", ir.Digest, res.Digest)
	}
	// Без пароля — 401.
	anon, _ := registry.New(registry.Options{Name: "anon", URL: os.Getenv("E2E_AUTH_REGISTRY_URL")})
	if err := anon.Ping(ctx(t)); registry.StatusCode(err) != http.StatusUnauthorized {
		t.Fatalf("anonymous access must be rejected, got %v", err)
	}
}

func TestE2EMultiPlatform(t *testing.T) {
	open := newClient(t, "E2E_REGISTRY_URL", "", "")
	dir := t.TempDir()
	repo := "e2e/multi-" + suffix()
	src := filepath.Join(dir, "oci.tar")
	ixDigest, per, err := registrytest.BuildOCILayout(src, "v1", "amd64", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	res, err := open.ImportImage(ctx(t), src, registry.ImportOptions{Repository: repo, Tag: "multi"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != ixDigest || !registry.IsIndex(res.MediaType) {
		t.Fatalf("expected index %s, got %+v", ixDigest, res)
	}
	ri, err := open.ResolveImage(ctx(t), repo, "multi", &registry.Platform{OS: "linux", Architecture: "arm64"})
	if err != nil || ri.Manifest.Digest != per["arm64"] {
		t.Fatalf("resolve arm64: %v", err)
	}
	// Импорт одной платформы под отдельным тегом.
	single, err := open.ImportImage(ctx(t), src, registry.ImportOptions{Repository: repo, Tag: "amd64-only", Platform: &registry.Platform{OS: "linux", Architecture: "amd64"}})
	if err != nil || single.Digest != per["amd64"] {
		t.Fatalf("single-platform import: %+v %v", single, err)
	}
}

// --- панель ---------------------------------------------------------------------

type panel struct {
	t          *testing.T
	base, user string
	pass, reg  string
	hc         *http.Client
}

func newPanel(t *testing.T) *panel {
	p := &panel{t: t, base: strings.TrimRight(env(t, "E2E_PANEL_URL", true), "/"),
		user: os.Getenv("E2E_PANEL_USER"), pass: os.Getenv("E2E_PANEL_PASSWORD"), reg: os.Getenv("E2E_PANEL_REGISTRY")}
	if p.reg == "" {
		p.reg = "local"
	}
	p.hc = &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // стенд с самоподписанным сертификатом
	}}
	return p
}

func (p *panel) do(method, path string, body io.Reader, auth bool, hdr map[string]string) (int, []byte, http.Header) {
	p.t.Helper()
	req, err := http.NewRequest(method, p.base+path, body)
	if err != nil {
		p.t.Fatal(err)
	}
	if auth && p.user != "" {
		req.SetBasicAuth(p.user, p.pass)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func (p *panel) api(path string, q url.Values) string {
	return "/api/registries/" + url.PathEscape(p.reg) + "/" + path + "?" + q.Encode()
}

func TestE2EPanel(t *testing.T) {
	p := newPanel(t)
	if code, _, _ := p.do("GET", "/healthz", nil, false, nil); code != 200 {
		t.Fatalf("healthz: %d", code)
	}
	if p.user != "" {
		if code, _, _ := p.do("GET", "/api/info", nil, false, nil); code != 401 {
			t.Fatalf("panel must require auth, got %d", code)
		}
	}
	code, body, _ := p.do("GET", "/api/info", nil, true, nil)
	if code != 200 || !bytes.Contains(body, []byte(`"name":"`+p.reg+`"`)) {
		t.Fatalf("info: %d %s", code, body)
	}
	code, body, _ = p.do("GET", "/", nil, true, nil)
	if code != 200 || !bytes.Contains(body, []byte("app.js")) {
		t.Fatalf("index page: %d", code)
	}

	// Загрузка образа через панель.
	dir := t.TempDir()
	src := filepath.Join(dir, "docker.tar")
	if _, err := registrytest.BuildDockerArchive(src, "example/panel:1", "amd64", 2); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(src)
	repo := "e2e/panel-" + suffix()
	q := url.Values{"repo": {repo}, "tag": {"v1"}}
	if code, _, _ := p.do("POST", p.api("upload", q), bytes.NewReader(data), true, nil); code != 403 {
		t.Fatalf("upload without CSRF header must be 403, got %d", code)
	}
	code, body, _ = p.do("POST", p.api("upload", q), bytes.NewReader(data), true, map[string]string{"X-Regpanel-Request": "1", "Content-Type": "application/x-tar"})
	if code != 200 {
		t.Fatalf("upload: %d %s", code, body)
	}
	var ir registry.ImportResult
	_ = json.Unmarshal(body, &ir)

	code, body, _ = p.do("GET", p.api("repositories", nil), nil, true, nil)
	if code != 200 || !bytes.Contains(body, []byte(`"`+repo+`"`)) {
		t.Fatalf("repositories: %d", code)
	}
	code, body, _ = p.do("GET", p.api("manifest", url.Values{"repo": {repo}, "ref": {"v1"}}), nil, true, nil)
	var mv struct {
		Kind   string `json:"kind"`
		Digest string `json:"digest"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
		Config map[string]any `json:"config"`
	}
	if code != 200 || json.Unmarshal(body, &mv) != nil || mv.Kind != "image" || mv.Digest != ir.Digest || len(mv.Layers) != 2 || mv.Config == nil {
		t.Fatalf("manifest view: %d %s", code, body)
	}
	code, body, hdr := p.do("GET", p.api("download/image", url.Values{"repo": {repo}, "ref": {"v1"}}), nil, true, nil)
	if code != 200 || !strings.Contains(hdr.Get("Content-Disposition"), ".tar") {
		t.Fatalf("download image: %d", code)
	}
	names := map[string]bool{}
	tr := tar.NewReader(bytes.NewReader(body))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("downloaded archive is broken: %v", err)
		}
		names[h.Name] = true
	}
	if !names["manifest.json"] || !names["index.json"] {
		t.Fatalf("archive entries: %v", names)
	}
	code, body, _ = p.do("GET", p.api("download/blob", url.Values{"repo": {repo}, "digest": {mv.Layers[0].Digest}}), nil, true, nil)
	if code != 200 || registry.DigestBytes("sha256", body) != mv.Layers[0].Digest {
		t.Fatalf("layer download: %d", code)
	}

	// Удаление тега через панель: без CSRF-заголовка — отказ, затем успех и тег исчезает.
	dq := url.Values{"repo": {repo}, "tag": {"v1"}}
	if code, _, _ := p.do("DELETE", p.api("tag", dq), nil, true, nil); code != 403 {
		t.Fatalf("delete without CSRF header must be 403, got %d", code)
	}
	code, body, _ = p.do("DELETE", p.api("tag", dq), nil, true, map[string]string{"X-Regpanel-Request": "1"})
	if code != 200 || !bytes.Contains(body, []byte(ir.Digest)) {
		t.Fatalf("delete tag: %d %s", code, body)
	}
	code, _, _ = p.do("GET", p.api("manifest", url.Values{"repo": {repo}, "ref": {"v1"}}), nil, true, nil)
	if code != 404 {
		t.Fatalf("deleted tag must be gone, got %d", code)
	}
}

func TestE2EPanelHotReload(t *testing.T) {
	p := newPanel(t)
	dir := env(t, "E2E_PANEL_CONF_DIR", true)
	extra := filepath.Join(dir, "99-e2e-hotreload.yaml")
	name := "e2e-" + suffix()
	cfg := fmt.Sprintf("registries:\n- name: %s\n  url: http://127.0.0.1:1\n  readOnly: true\n", name)
	if err := os.WriteFile(extra, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(extra) })
	waitInfo := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			_, body, _ := p.do("GET", "/api/info", nil, true, nil)
			if bytes.Contains(body, []byte(`"name":"`+name+`"`)) == want {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("registry %s presence=%v not observed after reload", name, want)
	}
	waitInfo(true)
	// Невалидная конфигурация не должна ломать работающую панель.
	if err := os.WriteFile(extra, []byte("registries: [oops\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	if code, _, _ := p.do("GET", "/api/info", nil, true, nil); code != 200 {
		t.Fatalf("panel broken by invalid config: %d", code)
	}
	waitInfo(true)
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	waitInfo(false)
}
