package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/registry"
	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

// fakeEnv — фейковый реестр и готовый MCP-сервер поверх него.
type fakeEnv struct {
	fr  *registrytest.Registry
	cfg *config.Config
	srv *Server
}

func newEnv(t *testing.T, mutate ...func(*config.Config)) *fakeEnv {
	t.Helper()
	fr := registrytest.New(registrytest.AuthBearer)
	t.Cleanup(fr.Close)
	fr.SeedImage("team/app", "v1", "amd64", 2)
	cfg := &config.Config{}
	cfg.Registries = []config.Registry{{Name: "main", URL: fr.URL(), Username: fr.Username, Password: fr.Password}}
	cfg.MCP.ReadOnly = ptr(false)
	for _, m := range mutate {
		m(cfg)
	}
	cfg.ApplyDefaults()
	regs, order, err := buildTestRegistries(cfg)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{Version: "test", Provider: func() Snapshot {
		return Snapshot{Config: cfg, Registries: regs, Order: order}
	}}
	return &fakeEnv{fr: fr, cfg: cfg, srv: &Server{App: app}}
}

func ptr[T any](v T) *T { return &v }

// buildTestRegistries повторяет server.BuildRegistries без импорта server
// (server импортирует mcp — обратная зависимость запрещена).
func buildTestRegistries(cfg *config.Config) (map[string]*registry.Client, []string, error) {
	m := map[string]*registry.Client{}
	var order []string
	for _, r := range cfg.Registries {
		c, err := registry.New(registry.Options{
			Name: r.Name, URL: r.URL, Username: r.Username, Password: r.Password,
			Timeout: r.Timeout, PageSize: r.PageSize, ReadOnly: r.ReadOnly,
		})
		if err != nil {
			return nil, nil, err
		}
		m[r.Name] = c
		order = append(order, r.Name)
	}
	return m, order, nil
}

func (e *fakeEnv) call(t *testing.T, method string, params any) *Response {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	resp := e.srv.Handle(context.Background(), &Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: method, Params: raw})
	if resp == nil {
		t.Fatalf("%s returned nil response", method)
	}
	return resp
}

func (e *fakeEnv) callTool(t *testing.T, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	resp := e.call(t, "tools/call", map[string]any{"name": name, "arguments": args})
	if resp.Error != nil {
		t.Fatalf("tools/call %s: %v", name, resp.Error)
	}
	m, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("result is %T", resp.Result)
	}
	isErr, _ := m["isError"].(bool)
	sc, _ := m["structuredContent"].(map[string]any)
	return sc, isErr
}

func TestInitialize(t *testing.T) {
	e := newEnv(t)
	resp := e.call(t, "initialize", map[string]any{"protocolVersion": "2025-03-26", "clientInfo": map[string]any{"name": "test"}})
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	m := resp.Result.(map[string]any)
	if m["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v", m["protocolVersion"])
	}
	if info, _ := m["serverInfo"].(map[string]any); info["name"] != "regpanel" {
		t.Fatalf("serverInfo = %v", m["serverInfo"])
	}
	// Неизвестная версия → новейшая известная.
	resp = e.call(t, "initialize", map[string]any{"protocolVersion": "1999-01-01"})
	if got := resp.Result.(map[string]any)["protocolVersion"]; got != ProtocolVersion {
		t.Fatalf("fallback version = %v", got)
	}
}

func TestPingAndNotifications(t *testing.T) {
	e := newEnv(t)
	resp := e.call(t, "ping", nil)
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("ping = %+v", resp)
	}
	// Уведомление не получает ответа.
	if got := e.srv.Handle(context.Background(), &Request{JSONRPC: "2.0", Method: "notifications/initialized"}); got != nil {
		t.Fatalf("notification returned %+v", got)
	}
	resp = e.call(t, "unknown/method", nil)
	if resp.Error == nil || resp.Error.Code != CodeMethodNotFound {
		t.Fatalf("unknown method = %+v", resp)
	}
}

func TestToolsListFiltering(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MCP.ReadOnly = ptr(true) })
	resp := e.call(t, "tools/list", nil)
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	tools := resp.Result.(map[string]any)["tools"].([]map[string]any)
	for _, tl := range tools {
		if ro, _ := tl["annotations"].(map[string]any)["readOnlyHint"].(bool); !ro {
			t.Fatalf("mutating tool %v listed in read-only mode", tl["name"])
		}
	}
	if len(tools) != 5 {
		t.Fatalf("read-only tools = %d, want 5", len(tools))
	}

	// Белый список.
	e2 := newEnv(t, func(c *config.Config) { c.MCP.Tools = []string{"list_tags"} })
	resp = e2.call(t, "tools/list", nil)
	tools = resp.Result.(map[string]any)["tools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["name"] != "list_tags" {
		t.Fatalf("allowlist tools = %v", tools)
	}
}

func TestToolsListAnnotations(t *testing.T) {
	e := newEnv(t)
	resp := e.call(t, "tools/list", nil)
	tools := resp.Result.(map[string]any)["tools"].([]map[string]any)
	want := map[string]bool{
		"list_registries": true, "list_repositories": true, "list_tags": true,
		"inspect_image": true, "get_manifest": true, "copy_image": false,
		"pull_external": false, "delete_tag": false, "delete_manifest": false,
	}
	if len(tools) != len(want) {
		t.Fatalf("tools = %d, want %d", len(tools), len(want))
	}
	for _, tl := range tools {
		name := tl["name"].(string)
		ann := tl["annotations"].(map[string]any)
		if ann["readOnlyHint"] != want[name] {
			t.Errorf("%s readOnlyHint = %v, want %v", name, ann["readOnlyHint"], want[name])
		}
		if _, ok := tl["inputSchema"].(map[string]any); !ok {
			t.Errorf("%s inputSchema type = %T", name, tl["inputSchema"])
		}
	}
}

func TestListTools(t *testing.T) {
	e := newEnv(t)
	sc, isErr := e.callTool(t, "list_registries", nil)
	if isErr {
		t.Fatalf("list_registries error: %v", sc)
	}
	regs := sc["registries"].([]map[string]any)
	if len(regs) != 1 || regs[0]["name"] != "main" {
		t.Fatalf("registries = %v", regs)
	}
	if _, leaked := regs[0]["password"]; leaked {
		t.Fatal("password leaked in list_registries")
	}

	sc, isErr = e.callTool(t, "list_repositories", nil)
	if isErr || len(sc["repositories"].([]string)) != 1 {
		t.Fatalf("repositories = %v, isErr=%v", sc["repositories"], isErr)
	}
	if sc["registry"] != "main" {
		t.Fatalf("registry = %v", sc["registry"])
	}

	sc, isErr = e.callTool(t, "list_tags", map[string]any{"repository": "team/app"})
	if isErr {
		t.Fatalf("list_tags error: %v", sc)
	}
	if tags := sc["tags"].([]string); len(tags) != 1 || tags[0] != "v1" {
		t.Fatalf("tags = %v", tags)
	}
}

func TestPickRegistry(t *testing.T) {
	// Несколько реестров: пустое имя неоднозначно.
	e := newEnv(t)
	e.cfg.Registries = append(e.cfg.Registries, config.Registry{Name: "second", URL: e.fr.URL(), Username: e.fr.Username, Password: e.fr.Password})
	regs, order, err := buildTestRegistries(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{Version: "test", Provider: func() Snapshot {
		return Snapshot{Config: e.cfg, Registries: regs, Order: order}
	}}
	e.srv = &Server{App: app}
	sc, isErr := e.callTool(t, "list_repositories", nil)
	if !isErr || !strings.Contains(fmt.Sprint(sc["error"]), "registry is required") {
		t.Fatalf("ambiguous pick: %v", sc)
	}
	// Белый список MCP скрывает второй реестр.
	e.cfg.MCP.Registries = []string{"second"}
	sc, isErr = e.callTool(t, "list_repositories", map[string]any{"registry": "main"})
	if !isErr || !strings.Contains(fmt.Sprint(sc["error"]), "not available") {
		t.Fatalf("allowlist pick: %v", sc)
	}
}

func TestInspectAndManifest(t *testing.T) {
	e := newEnv(t)
	sc, isErr := e.callTool(t, "inspect_image", map[string]any{"repository": "team/app", "reference": "v1"})
	if isErr {
		t.Fatalf("inspect error: %v", sc)
	}
	if sc["digest"] == "" || sc["mediaType"] == "" {
		t.Fatalf("inspect result = %v", sc)
	}
	cfg := sc["config"].(map[string]any)
	if cfg["architecture"] != "amd64" {
		t.Fatalf("architecture = %v", cfg["architecture"])
	}
	if cmd := cfg["cmd"].([]string); len(cmd) != 1 || cmd[0] != "/bin/sh" {
		t.Fatalf("cmd = %v", cmd)
	}

	sc, isErr = e.callTool(t, "get_manifest", map[string]any{"repository": "team/app", "reference": "v1", "raw": true})
	if isErr {
		t.Fatalf("manifest error: %v", sc)
	}
	raw, _ := sc["raw"].(string)
	if !strings.Contains(raw, "schemaVersion") {
		t.Fatalf("raw manifest = %q", raw)
	}
}

func TestDeleteTwoPhase(t *testing.T) {
	e := newEnv(t)
	// Первый шаг: без confirm — ничего не удалено.
	sc, isErr := e.callTool(t, "delete_tag", map[string]any{"repository": "team/app", "tag": "v1"})
	if !isErr || sc["confirmationRequired"] != true {
		t.Fatalf("step 1 = %v", sc)
	}
	dg := sc["digest"].(string)
	if _, ok := e.fr.HasTag("team/app", "v1"); !ok {
		t.Fatal("tag deleted without confirmation")
	}
	// Неверный confirm.
	sc, isErr = e.callTool(t, "delete_tag", map[string]any{"repository": "team/app", "tag": "v1", "confirm_digest": "sha256:bad"})
	if !isErr {
		t.Fatalf("bad confirm = %v", sc)
	}
	// Верный confirm.
	sc, isErr = e.callTool(t, "delete_tag", map[string]any{"repository": "team/app", "tag": "v1", "confirm_digest": dg})
	if isErr || sc["deleted"] != true {
		t.Fatalf("delete = %v", sc)
	}
	if _, ok := e.fr.HasTag("team/app", "v1"); ok {
		t.Fatal("tag not deleted")
	}
}

func TestDeleteManifestConfirmMismatch(t *testing.T) {
	e := newEnv(t)
	img := e.fr.SeedImage("team/app", "v2", "amd64", 1)
	sc, isErr := e.callTool(t, "delete_manifest", map[string]any{
		"repository": "team/app", "digest": img.Digest, "confirm_digest": "sha256:wrong",
	})
	if !isErr {
		t.Fatalf("mismatch = %v", sc)
	}
	sc, isErr = e.callTool(t, "delete_manifest", map[string]any{
		"repository": "team/app", "digest": img.Digest, "confirm_digest": img.Digest,
	})
	if isErr || sc["deleted"] != true {
		t.Fatalf("delete = %v", sc)
	}
}

func TestReadOnlyBlocksMutations(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MCP.ReadOnly = ptr(true) })
	// Инструмент скрыт — вызов отклоняется на уровне протокола.
	resp := e.call(t, "tools/call", map[string]any{"name": "delete_tag", "arguments": map[string]any{
		"repository": "team/app", "tag": "v1", "confirm_digest": "x",
	}})
	if resp.Error == nil || !strings.Contains(resp.Error.Message, "disabled") {
		t.Fatalf("read-only call = %+v", resp)
	}
}

func TestRegistryReadOnlyBlocksMutations(t *testing.T) {
	e := newEnv(t)
	e.cfg.Registries[0].ReadOnly = true
	regs, order, err := buildTestRegistries(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{Version: "test", Provider: func() Snapshot {
		return Snapshot{Config: e.cfg, Registries: regs, Order: order}
	}}
	e.srv = &Server{App: app}
	sc, isErr := e.callTool(t, "delete_tag", map[string]any{"repository": "team/app", "tag": "v1"})
	if !isErr || !strings.Contains(fmt.Sprint(sc["error"]), "read-only") {
		t.Fatalf("registry read-only = %v", sc)
	}
}

func TestCopyImageTwoPhase(t *testing.T) {
	e := newEnv(t)
	e.cfg.Registries = append(e.cfg.Registries, config.Registry{Name: "mirror", URL: e.fr.URL(), Username: e.fr.Username, Password: e.fr.Password})
	regs, order, err := buildTestRegistries(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = &Server{App: &App{Version: "test", Provider: func() Snapshot {
		return Snapshot{Config: e.cfg, Registries: regs, Order: order}
	}}}
	args := map[string]any{
		"sourceRegistry": "main", "sourceRepository": "team/app", "reference": "v1",
		"targetRegistry": "mirror", "targetRepository": "team/app", "targetTag": "copy",
	}
	sc, isErr := e.callTool(t, "copy_image", args)
	if !isErr || sc["confirmationRequired"] != true {
		t.Fatalf("step 1 = %v", sc)
	}
	args["confirm_digest"] = sc["digest"]
	sc, isErr = e.callTool(t, "copy_image", args)
	if isErr {
		t.Fatalf("copy error: %v", sc)
	}
	if sc["digest"] == "" {
		t.Fatalf("copy result = %v", sc)
	}
	if _, ok := e.fr.HasTag("team/app", "copy"); !ok {
		t.Fatal("copy did not create tag")
	}
}

// fileEnv — окружение с песочницей mcp.filesDir.
func fileEnv(t *testing.T, mutate ...func(*config.Config)) (*fakeEnv, string) {
	t.Helper()
	dir := t.TempDir()
	e := newEnv(t, append([]func(*config.Config){func(c *config.Config) { c.MCP.FilesDir = dir }}, mutate...)...)
	return e, dir
}

func TestFileToolsHiddenWithoutFilesDir(t *testing.T) {
	e := newEnv(t)
	resp := e.call(t, "tools/list", nil)
	for _, tl := range resp.Result.(map[string]any)["tools"].([]map[string]any) {
		if n := tl["name"]; n == "import_image" || n == "export_image" {
			t.Fatalf("file tool %v listed without mcp.filesDir", n)
		}
	}
	// Вызов всё равно отклоняется как скрытый инструмент.
	resp = e.call(t, "tools/call", map[string]any{"name": "import_image", "arguments": map[string]any{}})
	if resp.Error == nil {
		t.Fatalf("call without filesDir = %v", resp.Result)
	}
}

func TestFileToolsListedWithFilesDir(t *testing.T) {
	e, _ := fileEnv(t)
	resp := e.call(t, "tools/list", nil)
	seen := map[string]bool{}
	for _, tl := range resp.Result.(map[string]any)["tools"].([]map[string]any) {
		seen[tl["name"].(string)] = true
	}
	if !seen["import_image"] || !seen["export_image"] {
		t.Fatalf("file tools missing: %v", seen)
	}
	// readOnly по-прежнему скрывает их.
	e2, _ := fileEnv(t, func(c *config.Config) { c.MCP.ReadOnly = ptr(true) })
	resp = e2.call(t, "tools/list", nil)
	for _, tl := range resp.Result.(map[string]any)["tools"].([]map[string]any) {
		if n := tl["name"]; n == "import_image" || n == "export_image" {
			t.Fatalf("file tool %v listed in read-only mode", n)
		}
	}
}

func TestImportImageTool(t *testing.T) {
	e, dir := fileEnv(t)
	if _, err := registrytest.BuildDockerArchive(filepath.Join(dir, "img.tar"), "app:1.0", "amd64", 2); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{
		"file": "img.tar", "registry": "main", "repository": "imported", "tag": "1.0", "source": "app:1.0",
	}
	sc, isErr := e.callTool(t, "import_image", args)
	if !isErr || sc["confirmationRequired"] != true {
		t.Fatalf("step 1 = %v", sc)
	}
	if sc["target"] != "imported:1.0" {
		t.Fatalf("confirm target = %v", sc["target"])
	}
	args["confirm_target"] = "imported:other"
	sc, isErr = e.callTool(t, "import_image", args)
	if !isErr || sc["confirmationRequired"] != true || sc["expected"] != "imported:1.0" {
		t.Fatalf("mismatch = %v", sc)
	}
	args["confirm_target"] = "imported:1.0"
	sc, isErr = e.callTool(t, "import_image", args)
	if isErr {
		t.Fatalf("import error: %v", sc)
	}
	if sc["digest"] == "" || sc["format"] != "docker-archive" {
		t.Fatalf("import result = %v", sc)
	}
	if _, ok := e.fr.HasTag("imported", "1.0"); !ok {
		t.Fatal("import did not create tag")
	}

	// Побег из песочницы и абсолютный путь отвергаются.
	for _, bad := range []string{"../escape.tar", filepath.Join(dir, "img.tar")} {
		_, isErr = e.callTool(t, "import_image", map[string]any{
			"file": bad, "repository": "x", "tag": "1", "confirm_target": "x:1",
		})
		if !isErr {
			t.Fatalf("expected error for file %q", bad)
		}
	}
}

func TestImportImageToolReadOnlyRegistry(t *testing.T) {
	e, dir := fileEnv(t, func(c *config.Config) { c.Registries[0].ReadOnly = true })
	if _, err := registrytest.BuildDockerArchive(filepath.Join(dir, "img.tar"), "app:1.0", "amd64", 1); err != nil {
		t.Fatal(err)
	}
	_, isErr := e.callTool(t, "import_image", map[string]any{
		"file": "img.tar", "repository": "imported", "tag": "1.0", "confirm_target": "imported:1.0",
	})
	if !isErr {
		t.Fatal("import into read-only registry must fail")
	}
}

func TestExportImageTool(t *testing.T) {
	e, dir := fileEnv(t)
	args := map[string]any{"file": "out.tar", "repository": "team/app", "reference": "v1"}
	sc, isErr := e.callTool(t, "export_image", args)
	if isErr {
		t.Fatalf("export error: %v", sc)
	}
	if sc["digest"] == "" {
		t.Fatalf("export result = %v", sc)
	}
	fi, err := os.Stat(filepath.Join(dir, "out.tar"))
	if err != nil || fi.Size() == 0 {
		t.Fatalf("archive: %v, %v", fi, err)
	}
	// Повтор без overwrite — ошибка, с overwrite — успех.
	if _, isErr = e.callTool(t, "export_image", args); !isErr {
		t.Fatal("expected file-exists error")
	}
	args["overwrite"] = true
	if _, isErr = e.callTool(t, "export_image", args); isErr {
		t.Fatal("overwrite export failed")
	}
	// Абсолютный путь отвергается.
	if _, isErr = e.callTool(t, "export_image", map[string]any{
		"file": filepath.Join(dir, "abs.tar"), "repository": "team/app", "reference": "v1",
	}); !isErr {
		t.Fatal("absolute path must be rejected")
	}
}

func TestToolArgsValidation(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"list_tags", map[string]any{"repository": "Bad Name!"}, "invalid repository"},
		{"get_manifest", map[string]any{"repository": "team/app", "reference": "bad tag!"}, "invalid"},
		{"inspect_image", map[string]any{"repository": "team/app", "reference": "v1", "platform": "bad"}, "platform"},
		{"delete_manifest", map[string]any{"repository": "team/app", "digest": "notdigest", "confirm_digest": "x"}, "invalid digest"},
	}
	for _, tc := range cases {
		sc, isErr := e.callTool(t, tc.tool, tc.args)
		if !isErr || !strings.Contains(fmt.Sprint(sc["error"]), tc.want) {
			t.Errorf("%s: got %v, want error containing %q", tc.tool, sc, tc.want)
		}
	}
}

func TestSanitize(t *testing.T) {
	in := "line1\nline2\x00\x1b[31mred\u202egnp"
	got := sanitize(in, 100)
	for _, bad := range []string{"\n", "\x00", "\x1b", "\u202e"} {
		if strings.Contains(got, bad) {
			t.Fatalf("sanitize left %q in %q", bad, got)
		}
	}
	if got := sanitize(strings.Repeat("a", 300), 10); !strings.HasSuffix(got, "…") || len([]rune(got)) > 11 {
		t.Fatalf("truncate = %q", got)
	}
}

func TestHandleLineTransport(t *testing.T) {
	e := newEnv(t)
	out, err := HandleLine(context.Background(), e.srv, []byte(`{"jsonrpc":"2.0","id":7,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if string(resp.ID) != "7" {
		t.Fatalf("id = %s", resp.ID)
	}
	if out, _ := HandleLine(context.Background(), e.srv, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); out != nil {
		t.Fatalf("notification produced output: %s", out)
	}
	// Битое сообщение — ошибка с id=null.
	out, _ = HandleLine(context.Background(), e.srv, []byte(`{`))
	if !strings.Contains(string(out), `"error"`) {
		t.Fatalf("bad json = %s", out)
	}
}
