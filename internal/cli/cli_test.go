package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

type result struct {
	code           int
	stdout, stderr string
}

func runCLI(t *testing.T, envs map[string]string, stdin string, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, env{
		stdin: strings.NewReader(stdin), stdout: &out, stderr: &errb,
		getenv: func(k string) string { return envs[k] },
	})
	return result{code, out.String(), errb.String()}
}

func TestCLIFlow(t *testing.T) {
	fr := registrytest.New(registrytest.AuthBasic)
	defer fr.Close()
	img := fr.SeedImage("team/app", "v1", "amd64", 2)
	fr.SeedImage("other", "latest", "amd64", 1)
	envs := map[string]string{"REGPANEL_USERNAME": fr.Username, "REGPANEL_PASSWORD": fr.Password, "XDG_CONFIG_HOME": t.TempDir()}
	u := "--url=" + fr.URL()

	if r := runCLI(t, envs, "", u, "repos"); r.code != 0 || r.stdout != "other\nteam/app\n" {
		t.Fatalf("repos: %+v", r)
	}
	r := runCLI(t, envs, "", u, "--json", "tags", "team/app")
	var tags struct{ Tags []string }
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &tags) != nil || tags.Tags[0] != "v1" {
		t.Fatalf("tags: %+v", r)
	}
	if r := runCLI(t, envs, "", u, "manifest", "team/app:v1"); r.code != 0 || strings.TrimSpace(r.stdout) != string(img.Manifest) || !strings.Contains(r.stderr, img.Digest) {
		t.Fatalf("manifest: %+v", r)
	}
	if r := runCLI(t, envs, "", u, "config", "team/app:v1"); r.code != 0 || strings.TrimSpace(r.stdout) != string(img.Config) {
		t.Fatalf("config: %+v", r)
	}
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "app.tar")
	if r := runCLI(t, envs, "", u, "export", "team/app:v1", "-o", tarPath); r.code != 0 || !strings.Contains(r.stderr, "exported "+img.Digest) {
		t.Fatalf("export: %+v", r)
	}
	if r := runCLI(t, envs, "", u, "import", tarPath, "copy/app:v2", "-q"); r.code != 0 || !strings.Contains(r.stdout, "copy/app:v2@"+img.Digest) {
		t.Fatalf("import: %+v", r)
	}
	if _, ok := fr.HasTag("copy/app", "v2"); !ok {
		t.Fatal("tag not created")
	}
	var im struct{ Layers []struct{ Digest string } }
	_ = json.Unmarshal(img.Manifest, &im)
	layerPath := filepath.Join(dir, "layer.tgz")
	if r := runCLI(t, envs, "", u, "layer", "team/app@"+im.Layers[0].Digest, "-o", layerPath); r.code != 0 {
		t.Fatalf("layer: %+v", r)
	}
	if b, _ := os.ReadFile(layerPath); !bytes.Equal(b, img.Layers[0]) {
		t.Fatal("layer content mismatch")
	}
	// Ошибки: неверный пароль, несуществующий тег, неверные аргументы.
	bad := map[string]string{"REGPANEL_USERNAME": "user", "REGPANEL_PASSWORD": "nope", "XDG_CONFIG_HOME": envs["XDG_CONFIG_HOME"]}
	if r := runCLI(t, bad, "", u, "repos"); r.code != 1 || !strings.Contains(r.stderr, "401") {
		t.Fatalf("bad creds: %+v", r)
	}
	if r := runCLI(t, envs, "", u, "manifest", "team/app:nope"); r.code != 1 {
		t.Fatalf("missing tag: %+v", r)
	}
	if r := runCLI(t, envs, "", u, "export", "team/app:v1"); r.code != 2 {
		t.Fatalf("export without -o must be usage error: %+v", r)
	}
	if r := runCLI(t, envs, "", u, "import", tarPath, "copy/app@sha256:"+strings.Repeat("a", 64)); r.code != 2 {
		t.Fatalf("import to digest must be usage error: %+v", r)
	}
	// Неполные/битые файлы не остаются после ошибки выгрузки.
	if r := runCLI(t, envs, "", u, "export", "team/app:nope", "-o", filepath.Join(dir, "x.tar")); r.code != 1 {
		t.Fatalf("export missing: %+v", r)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part-") || e.Name() == "x.tar" {
			t.Fatalf("leftover file %s", e.Name())
		}
	}
}

func TestCLIDelete(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	img := fr.SeedImage("app", "v1", "amd64", 1)
	fr.SeedImage("app", "v2", "amd64", 1)
	envs := map[string]string{"XDG_CONFIG_HOME": t.TempDir()}
	u := "--url=" + fr.URL()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "regpanel.yaml")
	_ = os.WriteFile(cfg, []byte("registries:\n- name: ro\n  url: "+fr.URL()+"\n  readOnly: true\n"), 0o600)

	// Отказ без подтверждения (пустой stdin) — тег остаётся.
	if r := runCLI(t, envs, "", u, "delete", "app:v1"); r.code != 2 || !strings.Contains(r.stderr, "отменена") {
		t.Fatalf("unconfirmed delete must abort: %+v", r)
	}
	if _, ok := fr.HasTag("app", "v1"); !ok {
		t.Fatal("tag removed without confirmation")
	}
	// Подтверждение словом "yes".
	if r := runCLI(t, envs, "yes\n", u, "delete", "app:v1"); r.code != 0 || !strings.Contains(r.stdout, "deleted") || !strings.Contains(r.stdout, img.Digest) {
		t.Fatalf("delete by tag: %+v", r)
	}
	if _, ok := fr.HasTag("app", "v1"); ok {
		t.Fatal("tag v1 still present")
	}
	// -y и --json для удаления по digest.
	dg2, _ := fr.HasTag("app", "v2")
	r := runCLI(t, envs, "", u, "--json", "delete", "app@"+dg2, "-y")
	var res struct {
		Digest  string `json:"digest"`
		Deleted bool   `json:"deleted"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &res) != nil || res.Digest != dg2 || !res.Deleted {
		t.Fatalf("delete by digest: %+v", r)
	}
	// Реестр только для чтения.
	if r := runCLI(t, map[string]string{"XDG_CONFIG_HOME": dir}, "", "-c", cfg, "delete", "app:v9", "-y"); r.code != 1 || !strings.Contains(r.stderr, "read-only") {
		t.Fatalf("read-only delete: %+v", r)
	}
	// Битая ссылка — ошибка использования.
	if r := runCLI(t, envs, "", u, "delete", "app"); r.code != 2 {
		t.Fatalf("reference without tag/digest must be usage error: %+v", r)
	}
}

func TestCLIContainerAPICleanupAndGC(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.Seed(map[string][]registrytest.CTag{
		"team/app": {{Tag: "v1", Digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111"}, {Tag: "v2", Digest: "sha256:2222222222222222222222222222222222222222222222222222222222222222"}},
	})
	fc.CleanupFails["ghost"] = true
	dir := t.TempDir()
	writeCfg := func(path, extra string) {
		_ = os.WriteFile(path, fmt.Appendf(nil, `registries:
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
%s`, fc.URL(), fc.IdentityURL(), extra), 0o600)
	}
	cfg := filepath.Join(dir, "sel.yaml")
	writeCfg(cfg, "- name: ro\n  url: 'http://cr.invalid'\n  readOnly: true\n  containerAPI: {url: '"+fc.URL()+"', registry: test-registry, token: '"+fc.Token+"'}\n- name: plain\n  url: 'http://cr.invalid'\n")
	envs := map[string]string{"XDG_CONFIG_HOME": dir}

	// registries --ping: доступность проверяется через Container API (фейк-адрес недоступен как v2).
	r := runCLI(t, envs, "", "-c", cfg, "--json", "registries", "--ping")
	var rows []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &rows) != nil || len(rows) != 3 {
		t.Fatalf("registries: %+v %s", r, r.stdout)
	}
	if rows[0].Status != "ok" || !strings.HasPrefix(rows[2].Status, "ERROR") {
		t.Fatalf("ping statuses: %+v", rows)
	}

	// cleanup без подтверждения — отмена (код 2), ссылки на месте.
	if r := runCLI(t, envs, "", "-c", cfg, "cleanup", "team/app", "v1"); r.code != 2 || !strings.Contains(r.stderr, "отменена") {
		t.Fatalf("unconfirmed cleanup must abort: %+v", r)
	}
	if len(fc.Repos()["team/app"]) != 2 {
		t.Fatal("cleanup ran without confirmation")
	}
	// cleanup -y: v1 удалён, ghost — ошибка провайдера → код 1, список failed в stderr.
	r = runCLI(t, envs, "", "-c", cfg, "cleanup", "team/app", "v1", "ghost", "-y")
	if r.code != 1 || !strings.Contains(r.stdout, "удалено 1, ошибок 1") || !strings.Contains(r.stderr, "ghost: in use") {
		t.Fatalf("cleanup partial: %+v", r)
	}
	if got := fc.Repos()["team/app"]; len(got) != 1 || got[0].Tag != "v2" {
		t.Fatalf("repos after cleanup: %+v", got)
	}
	// cleanup с подтверждением "yes" по stdin + --json.
	r = runCLI(t, envs, "yes\n", "-c", cfg, "--json", "cleanup", "team/app", "v2")
	var cres struct {
		Deleted []string `json:"deleted"`
		Failed  []any    `json:"failed"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &cres) != nil || len(cres.Deleted) != 1 || cres.Deleted[0] != "v2" || len(cres.Failed) != 0 {
		t.Fatalf("cleanup json: %+v %s", r, r.stdout)
	}
	// Ошибки использования cleanup: нет репо/ссылок, битая ссылка, readOnly, нет backend.
	if r := runCLI(t, envs, "", "-c", cfg, "cleanup", "team/app", "-y"); r.code != 2 {
		t.Fatalf("cleanup without refs must be usage error: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "cleanup", "BAD..NAME", "v1", "-y"); r.code != 2 {
		t.Fatalf("cleanup bad repo: %+v", r)
	}
	if r := runCLI(t, envs, "yes\n", "-c", cfg, "cleanup", "team/app", "v1", "-r", "ro"); r.code != 1 || !strings.Contains(r.stderr, "read-only") {
		t.Fatalf("cleanup read-only: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "cleanup", "team/app", "v1", "-r", "plain", "-y"); r.code != 1 || !strings.Contains(r.stderr, "containerAPI") {
		t.Fatalf("cleanup without backend: %+v", r)
	}

	// gc: отмена без подтверждения, запуск с --untagged, --json, повторный 409.
	if r := runCLI(t, envs, "", "-c", cfg, "gc"); r.code != 2 || !strings.Contains(r.stderr, "отменена") {
		t.Fatalf("unconfirmed gc must abort: %+v", r)
	}
	r = runCLI(t, envs, "", "-c", cfg, "gc", "-y", "--untagged")
	if r.code != 0 || !strings.Contains(r.stdout, "запущена") || !strings.Contains(r.stdout, "delete-untagged=true") || !strings.Contains(r.stderr, "асинхронно") {
		t.Fatalf("gc: %+v", r)
	}
	if len(fc.GCCalls) != 1 || fc.GCCalls[0] != "true" {
		t.Fatalf("gc calls: %v", fc.GCCalls)
	}
	r = runCLI(t, envs, "", "-c", cfg, "--json", "gc", "-y")
	var gres struct {
		Started        bool `json:"started"`
		DeleteUntagged bool `json:"deleteUntagged"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &gres) != nil || !gres.Started || gres.DeleteUntagged {
		t.Fatalf("gc json: %+v %s", r, r.stdout)
	}
	fc.GCConflict = true
	if r := runCLI(t, envs, "", "-c", cfg, "gc", "-y"); r.code != 1 || !strings.Contains(r.stderr, "already in progress") {
		t.Fatalf("gc busy: %+v", r)
	}
	fc.GCConflict = false
	if r := runCLI(t, envs, "", "-c", cfg, "gc", "-y", "-r", "ro"); r.code != 1 || !strings.Contains(r.stderr, "read-only") {
		t.Fatalf("gc read-only: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "gc", "-y", "-r", "plain"); r.code != 1 || !strings.Contains(r.stderr, "containerAPI") {
		t.Fatalf("gc without backend: %+v", r)
	}
}

func TestCLIConfigFileAndMisc(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	fr.SeedImage("app", "v1", "amd64", 1)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "regpanel.yaml")
	_ = os.WriteFile(cfg, []byte("registries:\n- name: one\n  url: "+fr.URL()+"\n- name: two\n  url: "+fr.URL()+"\n  readOnly: true\n"), 0o600)
	envs := map[string]string{"XDG_CONFIG_HOME": dir}

	if r := runCLI(t, envs, "", "-c", cfg, "check-config"); r.code != 0 || !strings.Contains(r.stdout, "configuration OK") || !strings.Contains(r.stdout, "two") {
		t.Fatalf("check-config: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "registries", "--ping"); r.code != 0 || strings.Count(r.stdout, "ok") != 2 || !strings.Contains(r.stdout, "read-only") {
		t.Fatalf("registries: %+v", r)
	}
	if r := runCLI(t, map[string]string{"REGPANEL_CONFIG": cfg}, "", "-r", "two", "tags", "app"); r.code != 0 || r.stdout != "v1\n" {
		t.Fatalf("env config + -r: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "-r", "zzz", "repos"); r.code != 2 {
		t.Fatalf("unknown registry: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "-r", "two", "import", "/dev/null", "a:b"); r.code != 1 || !strings.Contains(r.stderr, "read-only") {
		t.Fatalf("read-only import: %+v", r)
	}
	if r := runCLI(t, envs, "", "bogus"); r.code != 2 {
		t.Fatalf("unknown command: %+v", r)
	}
	if r := runCLI(t, envs, "", "repos"); r.code != 2 || !strings.Contains(r.stderr, "конфигурация не найдена") {
		t.Fatalf("no config: %+v", r)
	}
	r := runCLI(t, envs, "s3cret\n", "hash-password", "--iterations", "100000")
	h, err := config.ParsePasswordHash(strings.TrimSpace(r.stdout))
	if r.code != 0 || err != nil || !h.Verify("s3cret") {
		t.Fatalf("hash-password: %+v %v", r, err)
	}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.NotFound(w, r)
	}))
	defer hs.Close()
	if r := runCLI(t, envs, "", "healthcheck", "--url", hs.URL+"/healthz"); r.code != 0 {
		t.Fatalf("healthcheck: %+v", r)
	}
	if r := runCLI(t, envs, "", "healthcheck", "--url", hs.URL+"/nope"); r.code != 1 {
		t.Fatalf("healthcheck failure: %+v", r)
	}
	if r := runCLI(t, envs, "", "version"); r.code != 0 || !strings.HasPrefix(r.stdout, "regpanel ") {
		t.Fatalf("version: %+v", r)
	}
}

func TestCLIMCPStdio(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	fr.SeedImage("team/app", "v1", "amd64", 1)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "regpanel.yaml")
	in := "registries:\n- {name: main, url: '" + fr.URL() + "'}\nmcp: {readOnly: true}\n"
	if err := os.WriteFile(cfgPath, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_tags","arguments":{"repository":"team/app"}}}`,
		`{"jsonrpc":"2.0","method":"unknown/notification"}`,
	}, "\n") + "\n"
	r := runCLI(t, map[string]string{"XDG_CONFIG_HOME": dir}, stdin, "-c", cfgPath, "mcp")
	if r.code != 0 {
		t.Fatalf("mcp exit %d: %s", r.code, r.stderr)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 3 {
		t.Fatalf("responses = %d, stdout:\n%s", len(lines), r.stdout)
	}
	var init struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &init); err != nil || init.Result.ProtocolVersion != "2025-06-18" || init.Result.ServerInfo.Name != "regpanel" {
		t.Fatalf("initialize = %s (%v)", lines[0], err)
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &list); err != nil || len(list.Result.Tools) != 5 {
		t.Fatalf("tools/list = %s (%v)", lines[1], err)
	}
	if !strings.Contains(lines[2], `"structuredContent"`) || !strings.Contains(lines[2], `"v1"`) {
		t.Fatalf("tools/call = %s", lines[2])
	}
	// В stdout нет ничего, кроме протокола (журнал ушёл в stderr).
	if !strings.Contains(r.stderr, "mcp server started") {
		t.Fatalf("stderr = %s", r.stderr)
	}
}

func TestCLIGlobalFlagsAfterCommand(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	fr.SeedImage("app", "v1", "amd64", 1)
	fr.SeedImage("app", "v2", "amd64", 1)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "regpanel.yaml")
	_ = os.WriteFile(cfg, []byte("registries:\n- name: one\n  url: "+fr.URL()+"\n- name: two\n  url: "+fr.URL()+"\n  readOnly: true\n"), 0o600)
	envs := map[string]string{"XDG_CONFIG_HOME": dir}

	// Глобальные флаги после команды и после позиционных аргументов.
	if r := runCLI(t, envs, "", "tags", "app", "-c", cfg); r.code != 0 || r.stdout != "v1\nv2\n" {
		t.Fatalf("tags -c after: %+v", r)
	}
	rj := runCLI(t, envs, "", "tags", "app", "--config="+cfg, "--json")
	var out struct {
		Tags []string `json:"tags"`
	}
	if rj.code != 0 || json.Unmarshal([]byte(rj.stdout), &out) != nil || len(out.Tags) != 2 {
		t.Fatalf("tags --config= --json: %+v", rj)
	}
	// Послекомандный флаг перекрывает предкомандный, --config добавляется.
	if r := runCLI(t, envs, "", "-r", "two", "tags", "app", "-r", "one", "-c", cfg); r.code != 0 || r.stdout != "v1\nv2\n" {
		t.Fatalf("override -r: %+v", r)
	}
	if r := runCLI(t, envs, "", "-c", cfg, "repos", "--json"); r.code != 0 && strings.Contains(r.stderr, "not defined") {
		t.Fatalf("repos --json: %+v", r)
	}
	// Висячий глобальный флаг без значения — ошибка разбора.
	if r := runCLI(t, envs, "", "tags", "app", "-c"); r.code != 2 {
		t.Fatalf("dangling -c: %+v", r)
	}
	// Коллизия: собственный --url healthcheck не вычёсывается как глобальный.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.NotFound(w, r)
	}))
	defer hs.Close()
	if r := runCLI(t, envs, "", "healthcheck", "--url", hs.URL+"/healthz"); r.code != 0 {
		t.Fatalf("healthcheck own --url: %+v", r)
	}
	// Флаг подкоманды (--to) не путается с глобальным (--json вычёсывается, --to остаётся).
	a := registrytest.New(registrytest.AuthNone)
	defer a.Close()
	b := registrytest.New(registrytest.AuthNone)
	defer b.Close()
	a.SeedImage("team/app", "v1", "amd64", 1)
	cfg2 := filepath.Join(dir, "copy.yaml")
	_ = os.WriteFile(cfg2, []byte("registries:\n- name: one\n  url: "+a.URL()+"\n- name: two\n  url: "+b.URL()+"\n"), 0o600)
	r := runCLI(t, envs, "", "copy", "team/app:v1", "mirror/app:v1", "--to", "two", "-q", "--json", "-c", cfg2)
	if r.code != 0 || !strings.Contains(r.stdout, "\"digest\"") {
		t.Fatalf("copy mixed flags: %+v", r)
	}
}

func TestCLICopy(t *testing.T) {
	a := registrytest.New(registrytest.AuthNone)
	defer a.Close()
	b := registrytest.New(registrytest.AuthNone)
	defer b.Close()
	img := a.SeedImage("team/app", "v1", "amd64", 2)

	dir := t.TempDir()
	cfg := filepath.Join(dir, "regpanel.yaml")
	_ = os.WriteFile(cfg, []byte("registries:\n- name: one\n  url: "+a.URL()+"\n- name: two\n  url: "+b.URL()+"\n"), 0o600)
	envs := map[string]string{"XDG_CONFIG_HOME": dir}

	// Успешное копирование в другой реестр.
	r := runCLI(t, envs, "", "-c", cfg, "copy", "team/app:v1", "mirror/app:stable", "--to", "two", "-q")
	if r.code != 0 || !strings.Contains(r.stdout, "copied") {
		t.Fatalf("copy: %+v", r)
	}
	if dg, ok := b.HasTag("mirror/app", "stable"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}

	// JSON-вывод.
	r = runCLI(t, envs, "", "-c", cfg, "--json", "copy", "team/app:v1", "mirror/app:v1", "--to", "two", "-q")
	var res struct {
		Digest       string `json:"digest"`
		Target       string `json:"target"`
		BlobsPushed  int    `json:"blobsPushed"`
		BlobsSkipped int    `json:"blobsSkipped"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &res) != nil || res.Digest != img.Digest || res.BlobsPushed != 0 {
		t.Fatalf("copy json: %+v %s", r, r.stdout)
	}

	// Приёмник только для чтения: readOnly задаётся в конфигурации.
	cfgRO := filepath.Join(dir, "ro.yaml")
	_ = os.WriteFile(cfgRO, []byte("registries:\n- name: one\n  url: "+a.URL()+"\n- name: two\n  url: "+b.URL()+"\n  readOnly: true\n"), 0o600)
	if r := runCLI(t, envs, "", "-c", cfgRO, "copy", "team/app:v1", "x:y", "--to", "two", "-q"); r.code != 1 || !strings.Contains(r.stderr, "read-only") {
		t.Fatalf("read-only target: %+v", r)
	}

	// Неизвестный приёмник.
	if r := runCLI(t, envs, "", "-c", cfg, "copy", "team/app:v1", "x:y", "--to", "nope", "-q"); r.code != 2 {
		t.Fatalf("unknown target: %+v", r)
	}
	// Источник без тега и digest.
	if r := runCLI(t, envs, "", "-c", cfg, "copy", "team/app", "x:y", "--to", "two", "-q"); r.code != 2 {
		t.Fatalf("bad source ref: %+v", r)
	}
	// Приёмник по digest недопустим.
	if r := runCLI(t, envs, "", "-c", cfg, "copy", "team/app:v1", "x@"+img.Digest, "--to", "two", "-q"); r.code != 2 {
		t.Fatalf("digest target: %+v", r)
	}
}

func TestCLIPull(t *testing.T) {
	src := registrytest.New(registrytest.AuthBasic) // приватный источник: user/pass
	defer src.Close()
	dst := registrytest.New(registrytest.AuthNone)
	defer dst.Close()
	img := src.SeedImage("team/app", "v1", "amd64", 2)

	dir := t.TempDir()
	cfg := filepath.Join(dir, "regpanel.yaml")
	_ = os.WriteFile(cfg, []byte("registries:\n- name: dst\n  url: "+dst.URL()+"\n"), 0o600)
	envs := map[string]string{"XDG_CONFIG_HOME": dir}

	// Успешный импорт (полный URL источника + креды через флаги).
	r := runCLI(t, envs, "", "-c", cfg, "pull", src.URL()+"/team/app:v1", "imported/app:v1", "--to", "dst",
		"--source-username", src.Username, "--source-password", src.Password, "-q")
	if r.code != 0 || !strings.Contains(r.stdout, "imported") {
		t.Fatalf("pull: %+v", r)
	}
	if dg, ok := dst.HasTag("imported/app", "v1"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}

	// Креды через env REGPANEL_SOURCE_PASSWORD.
	src.SeedImage("team/other", "v2", "amd64", 1)
	envsEnv := map[string]string{"XDG_CONFIG_HOME": dir, "REGPANEL_SOURCE_PASSWORD": src.Password}
	r = runCLI(t, envsEnv, "", "-c", cfg, "pull", src.URL()+"/team/other:v2", "imported/other:latest", "--to", "dst",
		"--source-username", src.Username, "-q")
	if r.code != 0 || !strings.Contains(r.stdout, "imported") {
		t.Fatalf("pull env password: %+v", r)
	}

	// JSON-вывод.
	r = runCLI(t, envs, "", "-c", cfg, "--json", "pull", src.URL()+"/team/app:v1", "imported/json:v1", "--to", "dst",
		"--source-username", src.Username, "--source-password", src.Password, "-q")
	var res struct {
		Digest      string `json:"digest"`
		Target      string `json:"target"`
		BlobsPushed int    `json:"blobsPushed"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &res) != nil || res.Digest != img.Digest {
		t.Fatalf("pull json: %+v %s", r, r.stdout)
	}

	// Неверные креды — ошибка (Ping отвергает 401).
	if r := runCLI(t, envs, "", "-c", cfg, "pull", src.URL()+"/team/app:v1", "x:y", "--to", "dst",
		"--source-username", src.Username, "--source-password", "wrong", "-q"); r.code != 1 || !strings.Contains(r.stderr, "401") {
		t.Fatalf("bad credentials: %+v", r)
	}

	// Неверная внешняя ссылка.
	if r := runCLI(t, envs, "", "-c", cfg, "pull", "ftp://host/app:1", "x:y", "--to", "dst", "-q"); r.code != 2 {
		t.Fatalf("bad source: %+v", r)
	}
	// Приёмник не repo:tag.
	if r := runCLI(t, envs, "", "-c", cfg, "pull", src.URL()+"/team/app:v1", "x@"+img.Digest, "--to", "dst",
		"--source-username", src.Username, "--source-password", src.Password, "-q"); r.code != 2 {
		t.Fatalf("digest target: %+v", r)
	}
	// Неизвестный приёмник.
	if r := runCLI(t, envs, "", "-c", cfg, "pull", src.URL()+"/team/app:v1", "x:y", "--to", "nope", "-q"); r.code != 2 {
		t.Fatalf("unknown target: %+v", r)
	}

	// Приёмник только для чтения.
	cfgRO := filepath.Join(dir, "ro.yaml")
	_ = os.WriteFile(cfgRO, []byte("registries:\n- name: dst\n  url: "+dst.URL()+"\n  readOnly: true\n"), 0o600)
	if r := runCLI(t, envs, "", "-c", cfgRO, "pull", src.URL()+"/team/app:v1", "x:y", "--to", "dst",
		"--source-username", src.Username, "--source-password", src.Password, "-q"); r.code != 1 || !strings.Contains(r.stderr, "readOnly") {
		t.Fatalf("read-only target: %+v", r)
	}

	// Multi-arch индекс + выбор платформы.
	src.SeedIndex("team/multi", "latest", "amd64", "arm64")
	r = runCLI(t, envs, "", "-c", cfg, "pull", src.URL()+"/team/multi:latest", "imported/single:latest", "--to", "dst",
		"--platform", "linux/arm64", "--source-username", src.Username, "--source-password", src.Password, "-q")
	if r.code != 0 {
		t.Fatalf("pull platform: %+v", r)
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
	if json.Unmarshal(mm, &mn) != nil || !strings.Contains(string(dst.Blob(mn.Config.Digest)), `"architecture":"arm64"`) {
		t.Fatalf("expected arm64 config: %s", mm)
	}
}
