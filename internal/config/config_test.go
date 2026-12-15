package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDefaults(t *testing.T) {
	l, err := LoadBytes([]byte("registries:\n- name: local\n  url: http://localhost:5000\n"))
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if c.Server.Listen != DefaultListen || !c.Server.IsLoopback() || c.Server.TLS.Enabled || c.Server.Auth.Basic.Enabled {
		t.Fatalf("unexpected defaults: %+v", c.Server)
	}
	if c.Registries[0].PullHost != "localhost:5000" || c.Registries[0].Timeout != DefaultRegistryTO {
		t.Fatalf("registry defaults: %+v", c.Registries[0])
	}
	if !c.Watch.IsEnabled() || c.Server.MaxUploadSize != DefaultMaxUpload {
		t.Fatal("watch/upload defaults")
	}
	if c.UI.Theme != "auto" {
		t.Fatalf("ui.theme default = %q, want auto", c.UI.Theme)
	}
	if c.UI.Language != "en" {
		t.Fatalf("ui.language default = %q, want en", c.UI.Language)
	}
}

func TestUITheme(t *testing.T) {
	for _, want := range []string{"auto", "light", "dark"} {
		l, err := LoadBytes([]byte("ui: {theme: " + want + "}\n"))
		if err != nil {
			t.Fatalf("theme %q: %v", want, err)
		}
		if l.Config.UI.Theme != want {
			t.Fatalf("theme = %q, want %q", l.Config.UI.Theme, want)
		}
	}
}

func TestUILanguage(t *testing.T) {
	for _, want := range []string{"en", "ru", "zh"} {
		l, err := LoadBytes([]byte("ui: {language: " + want + "}\n"))
		if err != nil {
			t.Fatalf("language %q: %v", want, err)
		}
		if l.Config.UI.Language != want {
			t.Fatalf("language = %q, want %q", l.Config.UI.Language, want)
		}
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"bad listen":            "server: {listen: nope}\n",
		"cert w/o key":          "server:\n  tls: {enabled: true, certFile: a.pem}\n",
		"auth no users":         "server:\n  auth:\n    basic: {enabled: true}\n",
		"two passwords":         "server:\n  auth:\n    basic:\n      enabled: true\n      users:\n      - {username: a, password: x, passwordHash: y}\n",
		"bad hash":              "server:\n  auth:\n    basic:\n      users:\n      - {username: a, passwordHash: 'md5$x'}\n",
		"dup registry":          "registries:\n- {name: a, url: 'http://x'}\n- {name: a, url: 'http://y'}\n",
		"bad scheme":            "registries:\n- {name: a, url: 'ftp://x'}\n",
		"creds in url":          "registries:\n- {name: a, url: 'http://u:p@x'}\n",
		"bad name":              "registries:\n- {name: 'a b', url: 'http://x'}\n",
		"token+user":            "registries:\n- {name: a, url: 'http://x', token: t, username: u}\n",
		"unknown field":         "server: {lisen: ':80'}\n",
		"bad level":             "log: {level: trace}\n",
		"bad theme":             "ui: {theme: neon}\n",
		"bad language":          "ui: {language: de}\n",
		"bad size":              "server: {maxUploadSize: 10XB}\n",
		"watch too often":       "watch: {interval: 10ms}\n",
		"mcp bad tool":          "mcp: {tools: [rm_rf]}\n",
		"mcp dup tool":          "mcp: {tools: [list_tags, list_tags]}\n",
		"mcp unknown reg":       "mcp: {registries: [nope]}\n",
		"mcp dup reg":           "registries:\n- {name: a, url: 'http://x'}\nmcp: {registries: [a, a]}\n",
		"mcp token bad hash":    "mcp:\n  auth:\n    tokens:\n    - {name: a, tokenHash: 'nope'}\n",
		"mcp relative filesDir": "mcp: {filesDir: files}\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadBytes([]byte(in)); err == nil {
				t.Fatalf("expected error for:\n%s", in)
			}
		})
	}
}

func TestMCPConfig(t *testing.T) {
	hash, err := HashPassword("s3cret", 100_000)
	if err != nil {
		t.Fatal(err)
	}
	in := `
registries:
- {name: a, url: 'http://x'}
- {name: b, url: 'http://y'}
mcp:
  enabled: true
  readOnly: false
  tools: [list_tags, delete_tag]
  registries: [b]
  filesDir: /var/lib/regpanel/files
  auth:
    tokens:
    - name: agent
      tokenHash: ` + hash + `
`
	l, err := LoadBytes([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	m := l.Config.MCP
	if !m.Enabled || m.IsReadOnly() {
		t.Fatalf("mcp flags: %+v", m)
	}
	if len(m.Tools) != 2 || len(m.Registries) != 1 || m.Registries[0] != "b" {
		t.Fatalf("mcp lists: %+v", m)
	}
	if len(m.Auth.Tokens) != 1 || m.Auth.Tokens[0].Name != "agent" {
		t.Fatalf("mcp tokens: %+v", m.Auth)
	}
	if m.FilesDir != "/var/lib/regpanel/files" {
		t.Fatalf("mcp filesDir = %q", m.FilesDir)
	}
	// readOnly по умолчанию включён, если не задан явно.
	def, err := LoadBytes([]byte("mcp: {enabled: true}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !def.Config.MCP.IsReadOnly() {
		t.Fatal("mcp.readOnly must default to true")
	}
}

func TestContainerAPI(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "iam-token")
	write(t, tok, "tokval\n")
	pw := filepath.Join(dir, "openstack-pass")
	write(t, pw, "p@ss\n")

	valid := `
registries:
- name: sel
  url: https://cr.selcloud.ru
  username: docker
  passwordFile: ` + tok + `
  containerAPI:
    url: https://cr.selcloud.ru/api/
    registry: my-registry
    repoPrefix: /my-registry/
    iam:
      authURL: https://cloud.api.selcloud.ru/identity/v3/auth/tokens
      username: api-user
      passwordFile: ` + pw + `
      domain: "123456"
      project: default
`
	l, err := LoadBytes([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	r := l.Config.Registries[0]
	ca := r.ContainerAPI
	if ca == nil {
		t.Fatal("containerAPI not parsed")
	}
	if ca.URL != "https://cr.selcloud.ru/api" || ca.Registry != "my-registry" || ca.RepoPrefix != "my-registry" {
		t.Fatalf("containerAPI: %+v", ca)
	}
	if ca.IAM == nil || ca.IAM.Password != "p@ss" || ca.IAM.AuthURL != "https://cloud.api.selcloud.ru/identity/v3/auth/tokens" {
		t.Fatalf("iam: %+v", ca.IAM)
	}
	if !contains(l.Files, pw) {
		t.Fatalf("passwordFile not tracked: %v", l.Files)
	}

	// статический токен из файла
	l2, err := LoadBytes([]byte(`
registries:
- name: sel
  url: https://cr.selcloud.ru
  containerAPI: {url: https://cr.selcloud.ru/api, registry: r1, tokenFile: ` + tok + `}
`))
	if err != nil {
		t.Fatal(err)
	}
	if l2.Config.Registries[0].ContainerAPI.Token != "tokval" {
		t.Fatalf("tokenFile: %+v", l2.Config.Registries[0].ContainerAPI)
	}

	bad := map[string]string{
		"no url":          "registries:\n- {name: a, url: 'http://x', containerAPI: {registry: r, token: t}}\n",
		"no registry":     "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', token: t}}\n",
		"no auth":         "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r}}\n",
		"iam+token":       "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r, token: t, iam: {authURL: 'http://id', username: u, password: p, domain: d, project: pr}}}\n",
		"token+tokenfile": "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r, token: t, tokenFile: /tmp/x}}\n",
		"iam no project":  "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r, iam: {authURL: 'http://id', username: u, password: p, domain: d}}}\n",
		"iam 2 pass":      "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r, iam: {authURL: 'http://id', username: u, password: p, passwordFile: /tmp/x, domain: d, project: pr}}}\n",
		"iam bad scheme":  "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r, iam: {authURL: 'ftp://id', username: u, password: p, domain: d, project: pr}}}\n",
		"unknown field":   "registries:\n- {name: a, url: 'http://x', containerAPI: {url: 'http://api', registry: r, token: t, extra: 1}}\n",
	}
	for name, in := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadBytes([]byte(in)); err == nil {
				t.Fatalf("expected error:\n%s", in)
			}
		})
	}
}

func TestByteSize(t *testing.T) {
	for in, want := range map[string]ByteSize{"1024": 1024, "1KiB": 1024, "10MiB": 10 << 20, "2GiB": 2 << 30, "1GB": 1e9, "5 MiB": 5 << 20} {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("%s: got %d, %v", in, got, err)
		}
	}
	if _, err := ParseByteSize("-1"); err == nil {
		t.Error("negative must fail")
	}
	if _, err := ParseByteSize("9999999999TiB"); err == nil {
		t.Error("overflow must fail")
	}
}

func TestExpandEnv(t *testing.T) {
	t.Setenv("RP_A", "va")
	t.Setenv("RP_EMPTY", "")
	cases := map[string]string{
		"x${RP_A}y":          "xvay",
		"${RP_MISSING:-def}": "def",
		"${RP_EMPTY:-def}":   "def",
		"${RP_EMPTY}":        "",
		"$$${RP_A}":          "$va",
		"price $5":           "price $5",
	}
	for in, want := range cases {
		got, err := ExpandEnv(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"${RP_MISSING}", "${", "${1A}"} {
		if _, err := ExpandEnv(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}

func TestPasswordHash(t *testing.T) {
	h, err := HashPassword("s3cret", minIterations)
	if err != nil {
		t.Fatal(err)
	}
	ph, err := ParsePasswordHash(h)
	if err != nil {
		t.Fatal(err)
	}
	if !ph.Verify("s3cret") || ph.Verify("S3cret") || ph.Verify("") {
		t.Fatal("verify mismatch")
	}
	if _, err := HashPassword("x", 10); err == nil {
		t.Fatal("too few iterations must fail")
	}
}

func TestLoadDirMergeAndSecrets(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "conf.d")
	if err := os.Mkdir(conf, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "pw")
	write(t, secret, "topsecret\n")
	t.Setenv("RP_PORT", "9090")
	write(t, filepath.Join(conf, "00-base.yaml"), "server:\n  listen: 127.0.0.1:${RP_PORT}\nregistries:\n- name: a\n  url: http://a:5000\n")
	write(t, filepath.Join(conf, "10-extra.yml"), "registries:\n- name: b\n  url: https://b\n  username: u\n  passwordFile: "+secret+"\nlog: {level: debug}\n")
	write(t, filepath.Join(conf, ".hidden.yaml"), "garbage: [")
	write(t, filepath.Join(conf, "README.txt"), "ignored")
	l, err := Load([]string{conf})
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if c.Server.Listen != "127.0.0.1:9090" || len(c.Registries) != 2 || c.Registries[1].Password != "topsecret" || c.Log.Level != "debug" {
		t.Fatalf("merged config wrong: %+v", c)
	}
	if len(l.Sources) != 2 || !contains(l.Files, secret) {
		t.Fatalf("files: %v", l.Files)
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

func TestWatcherReloadsAndKeepsOldOnError(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "c.yaml")
	write(t, f, "watch: {interval: 200ms}\nlog: {level: info}\n")
	l, err := Load([]string{f})
	if err != nil {
		t.Fatal(err)
	}
	var applied atomic.Value
	applied.Store("info")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &Watcher{Paths: []string{f}, Apply: func(n *Loaded) error { applied.Store(n.Config.Log.Level); return nil }}
	go w.Run(ctx, l)

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if applied.Load() == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("level not %q, got %v", want, applied.Load())
	}
	write(t, f, "watch: {interval: 200ms}\nlog: {level: debug}\n")
	waitFor("debug")
	write(t, f, "watch: {interval: 200ms}\nlog: {level: bogus}\n") // невалидно — игнорируется
	time.Sleep(700 * time.Millisecond)
	if applied.Load() != "debug" {
		t.Fatal("invalid config must not be applied")
	}
	// Атомарная замена через rename.
	tmp := filepath.Join(dir, "c.yaml.tmp")
	write(t, tmp, "watch: {interval: 200ms}\nlog: {level: warn}\n")
	if err := os.Rename(tmp, f); err != nil {
		t.Fatal(err)
	}
	waitFor("warn")
}

func TestRegistryLookup(t *testing.T) {
	l, err := LoadBytes([]byte("registries:\n- {name: a, url: 'http://a'}\n- {name: b, url: 'http://b'}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := l.Config.Registry(""); !ok || r.Name != "a" {
		t.Fatal("default registry must be first")
	}
	if r, ok := l.Config.Registry("b"); !ok || r.Name != "b" {
		t.Fatal("lookup b")
	}
	if _, ok := l.Config.Registry("zzz"); ok {
		t.Fatal("unknown must fail")
	}
	if !strings.Contains(DefaultListen, "127.0.0.1") {
		t.Fatal("default must be loopback")
	}
}
