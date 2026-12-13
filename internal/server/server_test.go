package server

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/registry"
	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

func loadCfg(t *testing.T, yaml string) *config.Loaded {
	t.Helper()
	l, err := config.LoadBytes([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func regYAML(fr *registrytest.Registry, name string) string {
	return fmt.Sprintf("- name: %s\n  url: %s\n  username: %s\n  password: %s\n", name, fr.URL(), fr.Username, fr.Password)
}

type fixture struct {
	fr  *registrytest.Registry
	srv *Server
	ts  *httptest.Server
	img registrytest.Image
}

func newFixture(t *testing.T, extra string) *fixture {
	t.Helper()
	fr := registrytest.New(registrytest.AuthBearer)
	t.Cleanup(fr.Close)
	img := fr.SeedImage("team/app", "v1", "amd64", 2)
	fr.SeedIndex("multi", "latest", "amd64", "arm64")
	l := loadCfg(t, "registries:\n"+regYAML(fr, "main")+extra)
	srv, err := New(l, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &fixture{fr: fr, srv: srv, ts: ts, img: img}
}

func (f *fixture) get(t *testing.T, path string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(f.ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestStaticAndHeaders(t *testing.T) {
	f := newFixture(t, "")
	resp, body := f.get(t, "/")
	if resp.StatusCode != 200 || !bytes.Contains(body, []byte("/static/app.js")) {
		t.Fatalf("index: %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("security headers missing: %v", resp.Header)
	}
	for _, p := range []string{"/static/app.js", "/static/i18n.js", "/static/style.css", "/static/favicon.svg"} {
		if r, _ := f.get(t, p); r.StatusCode != 200 {
			t.Fatalf("%s: %d", p, r.StatusCode)
		}
	}
	if r, _ := f.get(t, "/api/nope"); r.StatusCode != 404 {
		t.Fatal("unknown api must be 404")
	}
	if r, _ := f.get(t, "/healthz"); r.StatusCode != 200 {
		t.Fatal("healthz")
	}
}

func TestAPIBrowse(t *testing.T) {
	f := newFixture(t, "")
	_, b := f.get(t, "/api/info")
	var info struct {
		Registries []registryInfo `json:"registries"`
		Version    string         `json:"version"`
		Language   string         `json:"language"`
	}
	if err := json.Unmarshal(b, &info); err != nil || len(info.Registries) != 1 || info.Registries[0].PullHost != f.fr.Host() {
		t.Fatalf("info: %s", b)
	}
	if info.Language != "en" {
		t.Fatalf("default language = %q, want en", info.Language)
	}
	_, b = f.get(t, "/api/registries/main/repositories")
	if !bytes.Contains(b, []byte(`"team/app"`)) || !bytes.Contains(b, []byte(`"multi"`)) {
		t.Fatalf("repos: %s", b)
	}
	_, b = f.get(t, "/api/registries/main/tags?repo=team/app")
	if !bytes.Contains(b, []byte(`"v1"`)) {
		t.Fatalf("tags: %s", b)
	}
	resp, b := f.get(t, "/api/registries/main/manifest?repo=team/app&ref=v1")
	var mv manifestView
	if err := json.Unmarshal(b, &mv); err != nil || resp.StatusCode != 200 {
		t.Fatalf("manifest: %d %s", resp.StatusCode, b)
	}
	if mv.Kind != "image" || mv.Digest != f.img.Digest || len(mv.Layers) != 2 || mv.Config == nil || mv.PullRef != f.fr.Host()+"/team/app:v1" {
		t.Fatalf("view: %+v", mv)
	}
	_, b = f.get(t, "/api/registries/main/manifest?repo=multi&ref=latest")
	_ = json.Unmarshal(b, &mv)
	if mv.Kind != "index" || len(mv.Platforms) != 2 {
		t.Fatalf("index view: %s", b)
	}
	for path, want := range map[string]int{
		"/api/registries/nope/repositories":                 404,
		"/api/registries/main/tags":                         400,
		"/api/registries/main/tags?repo=Bad..Name":          400,
		"/api/registries/main/manifest?repo=team/app&ref=x": 404,
		"/api/registries/main/manifest?repo=a&ref=../../x":  400,
	} {
		if r, body := f.get(t, path); r.StatusCode != want {
			t.Errorf("%s: want %d, got %d %s", path, want, r.StatusCode, body)
		}
	}
}

func TestDownloads(t *testing.T) {
	f := newFixture(t, "")
	resp, b := f.get(t, "/api/registries/main/download/manifest?repo=team/app&ref=v1")
	if !bytes.Equal(b, f.img.Manifest) || !strings.Contains(resp.Header.Get("Content-Disposition"), `filename="team_app_v1.manifest.json"`) {
		t.Fatalf("manifest download: %v", resp.Header)
	}
	m := mustManifest(t, b)
	resp, b = f.get(t, "/api/registries/main/download/blob?repo=team/app&kind=layer&digest="+m.Layers[0].Digest)
	if resp.StatusCode != 200 || !bytes.Equal(b, f.img.Layers[0]) || !strings.HasSuffix(strings.Split(resp.Header.Get("Content-Disposition"), ";")[1], `.tar.gz"`) {
		t.Fatalf("blob download: %d %v", resp.StatusCode, resp.Header)
	}
	resp, b = f.get(t, "/api/registries/main/download/image?repo=multi&ref=latest&platform=linux/arm64")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-tar" {
		t.Fatalf("image download: %d %s", resp.StatusCode, b)
	}
	names := tarNames(t, b)
	if !names["manifest.json"] || !names["index.json"] || !names["oci-layout"] {
		t.Fatalf("archive entries: %v", names)
	}
	if r, body := f.get(t, "/api/registries/main/download/image?repo=multi&ref=latest&platform=linux/s390x"); r.StatusCode != 400 {
		t.Fatalf("missing platform must be 400, got %d %s", r.StatusCode, body)
	}
}

func mustManifest(t *testing.T, b []byte) *registry.ImageManifest {
	t.Helper()
	m := &registry.Manifest{MediaType: registry.DetectMediaType("", b), Raw: b}
	im, err := m.ParseImage()
	if err != nil {
		t.Fatal(err)
	}
	return im
}

func tarNames(t *testing.T, b []byte) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = true
	}
}

func TestUploadRoundtripAndCSRF(t *testing.T) {
	f := newFixture(t, "")
	_, archive := f.get(t, "/api/registries/main/download/image?repo=team/app&ref=v1")

	post := func(hdr map[string]string, q string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, f.ts.URL+"/api/registries/main/upload?"+q, bytes.NewReader(archive))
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
	if r, _ := post(nil, "repo=copy&tag=v9"); r.StatusCode != 403 {
		t.Fatalf("missing CSRF header must be 403, got %d", r.StatusCode)
	}
	if r, _ := post(map[string]string{csrfHeader: "1", "Origin": "https://evil.example"}, "repo=copy&tag=v9"); r.StatusCode != 403 {
		t.Fatalf("foreign origin must be 403, got %d", r.StatusCode)
	}
	if r, _ := post(map[string]string{csrfHeader: "1", "Sec-Fetch-Site": "cross-site"}, "repo=copy&tag=v9"); r.StatusCode != 403 {
		t.Fatalf("cross-site must be 403, got %d", r.StatusCode)
	}
	if r, _ := post(map[string]string{csrfHeader: "1"}, "repo=copy&tag=bad:tag"); r.StatusCode != 400 {
		t.Fatalf("bad tag must be 400, got %d", r.StatusCode)
	}
	r, b := post(map[string]string{csrfHeader: "1", "Origin": f.ts.URL}, "repo=copy&tag=v9")
	if r.StatusCode != 200 {
		t.Fatalf("upload: %d %s", r.StatusCode, b)
	}
	var res registry.ImportResult
	_ = json.Unmarshal(b, &res)
	if res.Digest != f.img.Digest {
		t.Fatalf("upload result: %s", b)
	}
	if dg, ok := f.fr.HasTag("copy", "v9"); !ok || dg != f.img.Digest {
		t.Fatal("image not pushed")
	}
}

func TestUploadLimitAndReadOnly(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	l := loadCfg(t, fmt.Sprintf("server: {maxUploadSize: 1KiB}\nregistries:\n- {name: rw, url: '%s'}\n- {name: ro, url: '%s', readOnly: true}\n", fr.URL(), fr.URL()))
	srv, err := New(l, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	send := func(reg string, n int) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/"+reg+"/upload?repo=a&tag=b", bytes.NewReader(make([]byte, n)))
		req.Header.Set(csrfHeader, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := send("rw", 4096); c != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", c)
	}
	if c := send("ro", 10); c != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only, got %d", c)
	}
	if c := send("rw", 100); c != http.StatusBadRequest {
		t.Fatalf("garbage archive must be 400, got %d", c)
	}
}

func TestDeleteAPI(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	img := fr.SeedImage("team/app", "v1", "amd64", 1)
	fr.SeedImage("team/app", "v2", "amd64", 1)
	l := loadCfg(t, fmt.Sprintf("registries:\n- {name: rw, url: '%s'}\n- {name: ro, url: '%s', readOnly: true}\n", fr.URL(), fr.URL()))
	srv, err := New(l, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	del := func(reg, path string, headers map[string]string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/registries/"+reg+path, nil)
		for k, v := range headers {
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
	csrf := map[string]string{csrfHeader: "1"}

	// Без CSRF-заголовка DELETE отклоняется.
	if r, _ := del("rw", "/tag?repo=team/app&tag=v1", nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF header must be 403, got %d", r.StatusCode)
	}
	// Реестр только для чтения.
	if r, _ := del("ro", "/tag?repo=team/app&tag=v1", csrf); r.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only registry must be 403, got %d", r.StatusCode)
	}
	// Неизвестный реестр.
	if r, _ := del("nope", "/tag?repo=team/app&tag=v1", csrf); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown registry must be 404, got %d", r.StatusCode)
	}
	// Отсутствующий тег.
	if r, _ := del("rw", "/tag?repo=team/app&tag=ghost", csrf); r.StatusCode != http.StatusNotFound {
		t.Fatalf("missing tag must be 404, got %d", r.StatusCode)
	}
	// Успешное удаление тега.
	r, b := del("rw", "/tag?repo=team/app&tag=v1", csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("delete tag: %d %s", r.StatusCode, b)
	}
	if !bytes.Contains(b, []byte(img.Digest)) {
		t.Fatalf("response must carry digest: %s", b)
	}
	if _, ok := fr.HasTag("team/app", "v1"); ok {
		t.Fatal("tag v1 still present")
	}
	if _, ok := fr.HasTag("team/app", "v2"); !ok {
		t.Fatal("tag v2 must survive")
	}
	// Удаление манифеста по digest (второй тег указывает на другой манифест).
	dg2, _ := fr.HasTag("team/app", "v2")
	if r, b := del("rw", "/manifest?repo=team/app&ref="+dg2, csrf); r.StatusCode != http.StatusOK {
		t.Fatalf("delete manifest: %d %s", r.StatusCode, b)
	}
	if _, ok := fr.HasTag("team/app", "v2"); ok {
		t.Fatal("tag v2 still present after manifest delete")
	}
}

func TestDeleteDisabledHelpfulMessage(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	fr.DeleteDisabled = true
	fr.SeedImage("app", "v1", "amd64", 1)
	l := loadCfg(t, fmt.Sprintf("registries:\n- {name: r, url: '%s'}\n", fr.URL()))
	srv, _ := New(l, Options{})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/registries/r/tag?repo=app&tag=v1", nil)
	req.Header.Set(csrfHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d %s", resp.StatusCode, b)
	}
	if !bytes.Contains(b, []byte("storage.delete.enabled")) || !bytes.Contains(b, []byte("REGISTRY_STORAGE_DELETE_ENABLED")) {
		t.Fatalf("405 must hint at enabling deletion: %s", b)
	}
}

// TestContainerAPI проверяет cleanup/gc через провайдерский Container API, флаг
// containerAPI в /api/info и маппинг ошибок (400 без backend, 403 readOnly, 409 GC-busy).
func TestContainerAPI(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.Seed(map[string][]registrytest.CTag{
		"team/app": {{Tag: "v1", Digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111"}, {Tag: "v2", Digest: "sha256:2222222222222222222222222222222222222222222222222222222222222222"}},
	})
	fc.CleanupFails["ghost"] = true
	l := loadCfg(t, fmt.Sprintf(`registries:
- name: sel
  url: 'http://cr.invalid'
  containerAPI:
    url: '%s'
    registry: test-registry
    iam:
      authURL: '%s'
      username: api-user
      password: pw
      domain: d
      project: p
- name: ro
  url: 'http://cr.invalid'
  readOnly: true
  containerAPI:
    url: '%s'
    registry: test-registry
    token: '%s'
- name: plain
  url: 'http://cr.invalid'
`, fc.URL(), fc.IdentityURL(), fc.URL(), fc.Token))
	srv, err := New(l, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	post := func(reg, path, body string, headers map[string]string) (*http.Response, []byte) {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/"+reg+path, rd)
		for k, v := range headers {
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
	csrf := map[string]string{csrfHeader: "1"}

	get := func(path string) (*http.Response, []byte) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	// /api/info: флаг containerAPI только у настроенных реестров.
	_, b := get("/api/info")
	var info struct {
		Registries []registryInfo `json:"registries"`
	}
	if err := json.Unmarshal(b, &info); err != nil {
		t.Fatal(err)
	}
	wantCA := map[string]bool{"sel": true, "ro": true, "plain": false}
	if len(info.Registries) != 3 {
		t.Fatalf("registries: %s", b)
	}
	for _, r := range info.Registries {
		if r.ContainerAPI != wantCA[r.Name] {
			t.Fatalf("info %s: containerAPI=%v, want %v", r.Name, r.ContainerAPI, wantCA[r.Name])
		}
	}

	// Cleanup: успех + частичные ошибки провайдера.
	r, b := post("sel", "/cleanup", `{"repo":"team/app","references":["v1","ghost","v1"]}`, csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("cleanup: %d %s", r.StatusCode, b)
	}
	var cres struct {
		Repository string   `json:"repository"`
		Deleted    []string `json:"deleted"`
		Failed     []struct {
			Reference string `json:"reference"`
			Error     string `json:"error"`
		} `json:"failed"`
	}
	if err := json.Unmarshal(b, &cres); err != nil {
		t.Fatal(err)
	}
	if cres.Repository != "team/app" || len(cres.Deleted) != 1 || cres.Deleted[0] != "v1" || len(cres.Failed) != 1 || cres.Failed[0].Reference != "ghost" {
		t.Fatalf("cleanup result: %s", b)
	}
	if got := fc.Repos()["team/app"]; len(got) != 1 || got[0].Tag != "v2" {
		t.Fatalf("repos after cleanup: %+v", got)
	}
	// Ошибки запроса cleanup: битое тело, пустые refs, отсутствует repo, нет backend, readOnly, без CSRF.
	if r, _ := post("sel", "/cleanup", `{bad`, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad json must be 400, got %d", r.StatusCode)
	}
	if r, _ := post("sel", "/cleanup", `{"repo":"team/app"}`, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty refs must be 400, got %d", r.StatusCode)
	}
	if r, _ := post("sel", "/cleanup", `{"references":["v1"]}`, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing repo must be 400, got %d", r.StatusCode)
	}
	if r, b := post("plain", "/cleanup", `{"repo":"team/app","references":["v1"]}`, csrf); r.StatusCode != http.StatusBadRequest || !bytes.Contains(b, []byte("containerAPI")) {
		t.Fatalf("no backend must be 400 with hint, got %d %s", r.StatusCode, b)
	}
	if r, _ := post("ro", "/cleanup", `{"repo":"team/app","references":["v1"]}`, csrf); r.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only cleanup must be 403, got %d", r.StatusCode)
	}
	if r, _ := post("sel", "/cleanup", `{"repo":"team/app","references":["v2"]}`, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF must be 403, got %d", r.StatusCode)
	}

	// GC: пустое тело — успех; 409 провайдера → 409 наружу; readOnly → 403; без backend → 400.
	r, b = post("sel", "/gc", "", csrf)
	if r.StatusCode != http.StatusOK || !bytes.Contains(b, []byte(`"started":true`)) {
		t.Fatalf("gc: %d %s", r.StatusCode, b)
	}
	if len(fc.GCCalls) != 1 || fc.GCCalls[0] != "false" {
		t.Fatalf("gc calls: %v", fc.GCCalls)
	}
	if r, b := post("sel", "/gc", `{"deleteUntagged":true}`, csrf); r.StatusCode != http.StatusOK || !bytes.Contains(b, []byte(`"deleteUntagged":true`)) {
		t.Fatalf("gc untagged: %d %s", r.StatusCode, b)
	}
	if len(fc.GCCalls) != 2 || fc.GCCalls[1] != "true" {
		t.Fatalf("gc calls: %v", fc.GCCalls)
	}
	fc.GCConflict = true
	if r, b := post("sel", "/gc", "", csrf); r.StatusCode != http.StatusConflict || !strings.Contains(string(b), "already") {
		t.Fatalf("gc busy must be 409, got %d %s", r.StatusCode, b)
	}
	fc.GCConflict = false
	if r, _ := post("ro", "/gc", "", csrf); r.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only gc must be 403, got %d", r.StatusCode)
	}
	if r, _ := post("plain", "/gc", "", csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("gc without backend must be 400, got %d", r.StatusCode)
	}

	// Регрессия: просмотр sel идёт через Container API (каталог с префиксом имени реестра).
	if r, b := get("/api/registries/sel/repositories"); r.StatusCode != http.StatusOK || !bytes.Contains(b, []byte("team/app")) {
		t.Fatalf("catalog via containerAPI: %d %s", r.StatusCode, b)
	}
}

func TestBasicAuthAndLimiter(t *testing.T) {
	hash, err := config.HashPassword("hashed-pw", 100_000)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fmt.Sprintf("server:\n  auth:\n    basic:\n      enabled: true\n      users:\n      - {username: admin, password: plain-pw}\n      - {username: ops, passwordHash: '%s'}\n", hash))
	do := func(user, pass string) int {
		req, _ := http.NewRequest(http.MethodGet, f.ts.URL+"/api/info", nil)
		if user != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == 401 && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic realm=") {
			t.Fatal("missing WWW-Authenticate")
		}
		return resp.StatusCode
	}
	if do("", "") != 401 || do("admin", "wrong") != 401 || do("ghost", "x") != 401 {
		t.Fatal("unauthenticated must be 401")
	}
	if do("admin", "plain-pw") != 200 || do("ops", "hashed-pw") != 200 || do("ops", "hashed-pw") != 200 {
		t.Fatal("valid credentials must pass")
	}
	if r, _ := f.get(t, "/healthz"); r.StatusCode != 200 {
		t.Fatal("healthz must not require auth")
	}
	for i := 0; i < 10; i++ {
		do("admin", "bad")
	}
	if c := do("admin", "plain-pw"); c != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after repeated failures, got %d", c)
	}
}

func TestRegistryAuthErrorIs502(t *testing.T) {
	fr := registrytest.New(registrytest.AuthBasic)
	defer fr.Close()
	l := loadCfg(t, fmt.Sprintf("registries:\n- {name: r, url: '%s', username: user, password: wrong}\n", fr.URL()))
	srv, _ := New(l, Options{})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/registries/r/repositories")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("registry 401 must map to 502, got %d", resp.StatusCode)
	}
}

func TestApplyHotReload(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	base := fmt.Sprintf("server: {listen: '127.0.0.1:0', shutdownTimeout: 2s}\nregistries:\n- {name: a, url: '%s'}\n", fr.URL())
	srv, err := New(loadCfg(t, base), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { srv.mu.Lock(); srv.stopLocked(time.Second); srv.mu.Unlock() }()
	addr := srv.Addr().String()
	get := func(c *http.Client, url string) (int, string) {
		resp, err := c.Get(url)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// 1. Новый реестр без перезапуска листенера.
	if err := srv.Apply(loadCfg(t, base+fmt.Sprintf("- {name: b, url: '%s'}\n", fr.URL()))); err != nil {
		t.Fatal(err)
	}
	if srv.Addr().String() != addr {
		t.Fatal("listener must not restart when only registries change")
	}
	if code, body := get(http.DefaultClient, "http://"+addr+"/api/info"); code != 200 || !strings.Contains(body, `"name":"b"`) {
		t.Fatalf("info after reload: %d %s", code, body)
	}
	// 2. Включение TLS (самоподписанный) — перезапуск листенера.
	tlsCfg := strings.Replace(base, "shutdownTimeout: 2s}", "shutdownTimeout: 2s, tls: {enabled: true}}", 1)
	if err := srv.Apply(loadCfg(t, tlsCfg)); err != nil {
		t.Fatal(err)
	}
	insecure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if code, body := get(insecure, "https://"+srv.Addr().String()+"/healthz"); code != 200 {
		t.Fatalf("https after reload: %d %s", code, body)
	}
	// 3. Включение basic auth.
	authCfg := tlsCfg + "  \n"
	authCfg = strings.Replace(authCfg, "tls: {enabled: true}}", "tls: {enabled: true}, auth: {basic: {enabled: true, users: [{username: u, password: p}]}}}", 1)
	if err := srv.Apply(loadCfg(t, authCfg)); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(insecure, "https://"+srv.Addr().String()+"/api/info"); code != 401 {
		t.Fatalf("auth must be enforced after reload, got %d", code)
	}
	// 4. Невозможный адрес — откат к прежнему листенеру.
	prev := srv.Addr().String()
	bad := strings.Replace(authCfg, "127.0.0.1:0", "203.0.113.1:1", 1)
	if err := srv.Apply(loadCfg(t, bad)); err == nil {
		t.Fatal("binding to a foreign address must fail")
	}
	if code, _ := get(insecure, "https://"+srv.Addr().String()+"/healthz"); code != 200 {
		t.Fatalf("server must roll back, prev addr %s now %s", prev, srv.Addr())
	}
}

func TestSelfSignedCacheAndCertFile(t *testing.T) {
	dir := t.TempDir()
	tc := config.TLS{Enabled: true, SelfSigned: config.SelfSigned{Hosts: []string{"localhost", "127.0.0.1"}, CacheDir: dir, ValidFor: 48 * time.Hour}}
	c1, fp1, err := loadCertificate(tc)
	if err != nil {
		t.Fatal(err)
	}
	_, fp2, err := loadCertificate(tc)
	if err != nil || fp1 != fp2 {
		t.Fatal("cached certificate must be reused")
	}
	if st, err := os.Stat(filepath.Join(dir, "selfsigned.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file permissions: %v", err)
	}
	tc.SelfSigned.Hosts = append(tc.SelfSigned.Hosts, "panel.local")
	_, fp3, err := loadCertificate(tc)
	if err != nil || fp3 == fp1 {
		t.Fatal("new host must regenerate certificate")
	}
	if !contains(c1.Leaf.DNSNames, "localhost") || len(c1.Leaf.IPAddresses) != 1 {
		t.Fatalf("SANs: %v %v", c1.Leaf.DNSNames, c1.Leaf.IPAddresses)
	}
	// Файловый сертификат.
	certPEM, keyPEM, _ := generateSelfSigned([]string{"x.example"}, time.Hour*24)
	cf, kf := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	_ = os.WriteFile(cf, certPEM, 0o600)
	_ = os.WriteFile(kf, keyPEM, 0o600)
	c, _, err := loadCertificate(config.TLS{Enabled: true, CertFile: cf, KeyFile: kf})
	if err != nil || c.Leaf.DNSNames[0] != "x.example" {
		t.Fatalf("cert file: %v", err)
	}
	if _, _, err := loadCertificate(config.TLS{Enabled: true, CertFile: cf, KeyFile: cf}); err == nil {
		t.Fatal("mismatched key must fail")
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestSafeFilename(t *testing.T) {
	if got := safeFilename("a/b", `v1"; x=..\evil`); got != "a_b_v1___x_.._evil" {
		t.Fatalf("got %q", got)
	}
}

func TestCopyAPI(t *testing.T) {
	src := registrytest.New(registrytest.AuthNone)
	defer src.Close()
	dst := registrytest.New(registrytest.AuthNone)
	defer dst.Close()
	img := src.SeedImage("team/app", "v1", "amd64", 2)
	src.SeedIndex("team/multi", "latest", "amd64", "arm64")

	l := loadCfg(t, fmt.Sprintf("registries:\n- {name: src, url: '%s'}\n- {name: dst, url: '%s'}\n- {name: ro, url: '%s', readOnly: true}\n", src.URL(), dst.URL(), dst.URL()))
	srv, err := New(l, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	post := func(reg, query string, headers map[string]string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/"+reg+"/copy?"+query, nil)
		for k, v := range headers {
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
	csrf := map[string]string{csrfHeader: "1"}

	// Без CSRF-заголовка — 403.
	if r, _ := post("src", "repo=team/app&ref=v1&target=dst", nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF header must be 403, got %d", r.StatusCode)
	}
	// Неизвестный реестр-источник.
	if r, _ := post("nope", "repo=team/app&ref=v1&target=dst", csrf); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown source must be 404, got %d", r.StatusCode)
	}
	// Неизвестный реестр-приёмник.
	if r, _ := post("src", "repo=team/app&ref=v1&target=nope", csrf); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown target must be 404, got %d", r.StatusCode)
	}
	// Приёмник только для чтения.
	if r, _ := post("src", "repo=team/app&ref=v1&target=ro", csrf); r.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only target must be 403, got %d", r.StatusCode)
	}
	// Успешное копирование образа.
	r, b := post("src", "repo=team/app&ref=v1&target=dst", csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("copy: %d %s", r.StatusCode, b)
	}
	var res registry.CopyResult
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	if res.Digest != img.Digest || res.Target != "dst/team/app:v1" {
		t.Fatalf("result: %+v", res)
	}
	// Имя клиента в отчёте — из конфигурации (dst), Source — src.
	if !strings.HasSuffix(res.Source, "/team/app:v1") {
		t.Fatalf("source = %q", res.Source)
	}
	if dg, ok := dst.HasTag("team/app", "v1"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}

	// Переименование при копировании: dstRepo/dstTag.
	r, b = post("src", "repo=team/app&ref=v1&target=dst&dstRepo=mirror/app&dstTag=stable", csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("copy renamed: %d %s", r.StatusCode, b)
	}
	if dg, ok := dst.HasTag("mirror/app", "stable"); !ok || dg != img.Digest {
		t.Fatalf("renamed tag: %s %v", dg, ok)
	}

	// Копирование всего индекса.
	r, b = post("src", "repo=team/multi&ref=latest&target=dst", csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("copy index: %d %s", r.StatusCode, b)
	}
	if dg, ok := dst.HasTag("team/multi", "latest"); !ok || dg == "" {
		t.Fatalf("index tag missing: %s %v", dg, ok)
	}

	// Копирование по digest без dstTag — ошибка параметров.
	dg, _ := src.HasTag("team/app", "v1")
	if r, _ := post("src", "repo=team/app&ref="+dg+"&target=dst", csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("digest source without dstTag must be 400, got %d", r.StatusCode)
	}
	// С dstTag — успех.
	if r, b := post("src", "repo=team/app&ref="+dg+"&target=dst&dstTag=from-digest", csrf); r.StatusCode != http.StatusOK {
		t.Fatalf("copy by digest with dstTag: %d %s", r.StatusCode, b)
	}
}

func TestPullAPI(t *testing.T) {
	src := registrytest.New(registrytest.AuthBasic) // приватный источник: user/pass
	defer src.Close()
	dst := registrytest.New(registrytest.AuthNone)
	defer dst.Close()
	img := src.SeedImage("team/app", "v1", "amd64", 2)
	srcDg, _ := src.HasTag("team/app", "v1")

	host, _, _ := strings.Cut(strings.TrimPrefix(src.URL(), "http://"), ":")
	cfgBase := fmt.Sprintf("registries:\n- {name: dst, url: '%s'}\n- {name: ro, url: '%s', readOnly: true}\n", dst.URL(), dst.URL())

	newSrv := func(t *testing.T, extra string) *httptest.Server {
		l := loadCfg(t, cfgBase+extra)
		s, err := New(l, Options{})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(s.Handler())
		t.Cleanup(ts.Close)
		return ts
	}

	pull := func(ts *httptest.Server, reg string, body any, headers map[string]string) (*http.Response, []byte) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/"+reg+"/pull", bytes.NewReader(b))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp, out
	}
	csrf := map[string]string{csrfHeader: "1"}

	tsPriv := newSrv(t, "server:\n  externalRegistries:\n    allowPrivate: true\n")

	// Без CSRF-заголовка — 403.
	if r, _ := pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/app"}, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF header must be 403, got %d", r.StatusCode)
	}
	// Неизвестный реестр-приёмник.
	if r, _ := pull(tsPriv, "nope", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/app"}, csrf); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown registry must be 404, got %d", r.StatusCode)
	}
	// Приёмник только для чтения.
	if r, _ := pull(tsPriv, "ro", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/app"}, csrf); r.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only target must be 403, got %d", r.StatusCode)
	}
	// Неверный источник.
	if r, _ := pull(tsPriv, "dst", map[string]string{"source": "ftp://host/app:1", "repo": "x"}, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid source must be 400, got %d", r.StatusCode)
	}
	// Неполное тело: без repo.
	if r, _ := pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/app:v1"}, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing repo must be 400, got %d", r.StatusCode)
	}
	// Digest-источник без тега.
	if r, _ := pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/app@" + srcDg, "repo": "imported/app"}, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("digest source without tag must be 400, got %d", r.StatusCode)
	}
	// Неверные креды приватного источника — 502.
	if r, _ := pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/app", "username": "user", "password": "wrong"}, csrf); r.StatusCode != http.StatusBadGateway {
		t.Fatalf("bad source credentials must be 502, got %d", r.StatusCode)
	}
	// Успешный импорт (тег по умолчанию из источника).
	r, b := pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/app", "username": "user", "password": "pass"}, csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("pull: %d %s", r.StatusCode, b)
	}
	var res registry.CopyResult
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	if res.Digest != img.Digest || res.Target != "dst/imported/app:v1" {
		t.Fatalf("result: %+v", res)
	}
	if dg, ok := dst.HasTag("imported/app", "v1"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}

	// Явный тег и импорт по digest.
	r, b = pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/app@" + srcDg, "repo": "imported/app", "tag": "from-digest", "username": "user", "password": "pass"}, csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("pull by digest: %d %s", r.StatusCode, b)
	}
	if _, ok := dst.HasTag("imported/app", "from-digest"); !ok {
		t.Fatal("digest import tag missing")
	}

	// Multi-arch индекс переносится целиком.
	src.SeedIndex("team/multi", "latest", "amd64", "arm64")
	r, b = pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/multi:latest", "repo": "imported/multi", "username": "user", "password": "pass"}, csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("pull index: %d %s", r.StatusCode, b)
	}
	if dg, ok := dst.HasTag("imported/multi", "latest"); !ok || dg == "" {
		t.Fatalf("index tag missing: %s %v", dg, ok)
	}

	// Выбор платформы.
	r, b = pull(tsPriv, "dst", map[string]string{"source": src.URL() + "/team/multi:latest", "repo": "imported/single", "platform": "linux/arm64", "username": "user", "password": "pass"}, csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("pull platform: %d %s", r.StatusCode, b)
	}
	mm, err := dst.Manifest("imported/single", "latest")
	if err != nil {
		t.Fatal(err)
	}
	var mn struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if err := json.Unmarshal(mm, &mn); err != nil {
		t.Fatal(err)
	}
	cfgBlob := dst.Blob(mn.Config.Digest)
	if len(cfgBlob) == 0 || !strings.Contains(string(cfgBlob), `"architecture":"arm64"`) {
		t.Fatalf("expected arm64 config, got %s", cfgBlob)
	}

	// SSRF: приватный адрес источника без разрешения — 400 (и до запроса к источнику).
	tsLock := newSrv(t, "server:\n  externalRegistries:\n    enabled: false\n")
	if r, _ := pull(tsLock, "dst", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "x"}, csrf); r.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled must be 403, got %d", r.StatusCode)
	}
	tsPub := newSrv(t, "") // private по умолчанию; источник — loopback без allowlist
	if r, _ := pull(tsPub, "dst", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "x"}, csrf); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("private source without permission must be 400, got %d", r.StatusCode)
	}
	// Хост из allowedHosts разрешён даже с внутренним адресом.
	tsAllow := newSrv(t, fmt.Sprintf("server:\n  externalRegistries:\n    allowedHosts: ['%s']\n", host))
	r, b = pull(tsAllow, "dst", map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/allowed", "username": "user", "password": "pass"}, csrf)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("allowlist host must be permitted: %d %s", r.StatusCode, b)
	}
	if _, ok := dst.HasTag("imported/allowed", "v1"); !ok {
		t.Fatal("allowlist import tag missing")
	}
}

// readStreamEvents читает NDJSON-ответ построчно в события {stage, ...}.
func readStreamEvents(t *testing.T, body io.Reader) []map[string]any {
	t.Helper()
	var evs []map[string]any
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad stream line %q: %v", line, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func TestPullStream(t *testing.T) {
	src := registrytest.New(registrytest.AuthBasic)
	defer src.Close()
	dst := registrytest.New(registrytest.AuthNone)
	defer dst.Close()
	img := src.SeedImage("team/app", "v1", "amd64", 3)

	l := loadCfg(t, fmt.Sprintf("registries:\n- {name: dst, url: '%s'}\nserver:\n  externalRegistries:\n    allowPrivate: true\n", dst.URL()))
	srv, err := New(l, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	body := map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/stream", "username": "user", "password": "pass"}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/dst/pull", bytes.NewReader(b))
	req.Header.Set(csrfHeader, "1")
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream pull: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("content type: %q", ct)
	}
	evs := readStreamEvents(t, resp.Body)
	if len(evs) == 0 || evs[len(evs)-1]["stage"] != "done" {
		t.Fatalf("last event must be done: %v", evs)
	}
	var blobEvents int
	for _, ev := range evs[:len(evs)-1] {
		if ev["stage"] == "blob" || ev["stage"] == "skip" {
			blobEvents++
		}
	}
	if blobEvents == 0 {
		t.Fatalf("expected blob/skip events: %v", evs)
	}
	final := evs[len(evs)-1]["result"].(map[string]any)
	if final["digest"] != img.Digest || final["target"] != "dst/imported/stream:v1" {
		t.Fatalf("final result: %v", final)
	}
	if dg, ok := dst.HasTag("imported/stream", "v1"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}

	// Ошибка после начала стрима: HTTP 200, событие error.
	bad := map[string]string{"source": src.URL() + "/team/app:v1", "repo": "imported/bad", "username": "user", "password": "wrong"}
	b, _ = json.Marshal(bad)
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/dst/pull", bytes.NewReader(b))
	req2.Header.Set(csrfHeader, "1")
	req2.Header.Set("Accept", "application/x-ndjson")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("stream error status must stay 200: %d", resp2.StatusCode)
	}
	evs = readStreamEvents(t, resp2.Body)
	if len(evs) == 0 || evs[len(evs)-1]["stage"] != "error" || !strings.Contains(evs[len(evs)-1]["error"].(string), "401") {
		t.Fatalf("error event: %v", evs)
	}

	// Ошибка до начала стрима (валидация) — обычный JSON-ответ.
	inv := map[string]string{"source": "ftp://host/app:1", "repo": "x"}
	b, _ = json.Marshal(inv)
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/dst/pull", bytes.NewReader(b))
	req3.Header.Set(csrfHeader, "1")
	req3.Header.Set("Accept", "application/x-ndjson")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Fatalf("validation error must be 400: %d", resp3.StatusCode)
	}
	var em map[string]string
	if err := json.NewDecoder(resp3.Body).Decode(&em); err != nil || em["error"] == "" {
		t.Fatalf("validation error body: %v %v", em, err)
	}
}

func TestCopyStream(t *testing.T) {
	src := registrytest.New(registrytest.AuthNone)
	defer src.Close()
	dst := registrytest.New(registrytest.AuthNone)
	defer dst.Close()
	img := src.SeedImage("team/app", "v1", "amd64", 2)

	l := loadCfg(t, fmt.Sprintf("registries:\n- {name: src, url: '%s'}\n- {name: dst, url: '%s'}\n", src.URL(), dst.URL()))
	srv, err := New(l, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/registries/src/copy?repo=team/app&ref=v1&target=dst&dstRepo=mirror/app&dstTag=stable", nil)
	req.Header.Set(csrfHeader, "1")
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	evs := readStreamEvents(t, resp.Body)
	if len(evs) == 0 || evs[len(evs)-1]["stage"] != "done" {
		t.Fatalf("last event must be done: %v", evs)
	}
	final := evs[len(evs)-1]["result"].(map[string]any)
	if final["digest"] != img.Digest || final["target"] != "dst/mirror/app:stable" {
		t.Fatalf("final result: %v", final)
	}
	if dg, ok := dst.HasTag("mirror/app", "stable"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}
}
