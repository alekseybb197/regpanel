package registry

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

func newContainerClient(t *testing.T, fc *registrytest.Container, prefix string, mutate ...func(*Options)) *Client {
	t.Helper()
	o := Options{
		Name: "sel", URL: "http://docker.invalid", Timeout: 10 * time.Second,
		ContainerAPI: &ContainerAPIOptions{
			URL:        fc.URL(),
			Registry:   fc.RegistryName,
			RepoPrefix: prefix,
			IAM:        &IAMOptions{AuthURL: fc.IdentityURL(), Username: "api-user", Password: "pw", Domain: "d", Project: "p"},
		},
	}
	for _, m := range mutate {
		m(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestContainerBackend(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	const (
		daa = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		dbb = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		dcc = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)
	fc.Seed(map[string][]registrytest.CTag{
		"team/app":    {{Tag: "v1", Digest: daa}, {Tag: "v2", Digest: dbb}},
		"team/worker": {{Tag: "latest", Digest: dcc}},
	})
	c := newContainerClient(t, fc, "test-registry")
	ctx := context.Background()

	if !c.HasContainerAPI() {
		t.Fatal("HasContainerAPI = false")
	}
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	repos, err := c.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"test-registry/team/app", "test-registry/team/worker"}
	if !reflect.DeepEqual(repos, want) {
		t.Fatalf("catalog = %v, want %v", repos, want)
	}
	tags, err := c.Tags(ctx, "test-registry/team/app")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tags, []string{"v1", "v2"}) {
		t.Fatalf("tags = %v", tags)
	}

	// Удаление тега: напрямую, digest из кешированного Tags.
	d, err := c.DeleteTag(ctx, "test-registry/team/app", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if d != daa {
		t.Fatalf("DeleteTag digest = %q, want %q", d, daa)
	}
	if got := fc.Repos()["team/app"]; len(got) != 1 || got[0].Tag != "v2" {
		t.Fatalf("after delete: %+v", got)
	}
	// Манифест по digest.
	if err := c.DeleteManifest(ctx, "test-registry/team/app", dbb); err != nil {
		t.Fatal(err)
	}
	if got := len(fc.Repos()["team/app"]); got != 0 {
		t.Fatalf("repo not empty: %d", got)
	}
}

func TestContainerPingNoRegistry(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	c := newContainerClient(t, fc, "")
	// перезаписываем ref на неизвестный
	c.catalog.(*containerAPI).regRef = "missing"
	err := c.Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found, got %v", err)
	}
}

func TestContainer401Retry(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.Seed(map[string][]registrytest.CTag{"a": {{Tag: "v1", Digest: "sha256:x"}}})
	c := newContainerClient(t, fc, "")
	ctx := context.Background()
	if _, err := c.Catalog(ctx); err != nil { // прогреть резолв id и токен
		t.Fatal(err)
	}
	before := fc.Issues
	fc.FailNext = true
	repos, err := c.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(repos, []string{"a"}) {
		t.Fatalf("repos: %v", repos)
	}
	if fc.Issues <= before {
		t.Fatalf("token was not reissued after 401 (issues %d -> unchanged)", before)
	}
}

func TestContainerCleanupAndGC(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.Seed(map[string][]registrytest.CTag{
		"team/app": {{Tag: "v1", Digest: "sha256:1"}, {Tag: "v2", Digest: "sha256:2"}, {Tag: "old", Digest: "sha256:3"}},
	})
	fc.CleanupFails["old"] = true
	c := newContainerClient(t, fc, "")
	ctx := context.Background()

	res, err := c.Cleanup(ctx, "team/app", []string{"v1", "v2", "old"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Deleted, []string{"v1", "v2"}) {
		t.Fatalf("deleted: %v", res.Deleted)
	}
	if len(res.Failed) != 1 || res.Failed[0].Reference != "old" || res.Failed[0].Error != "in use" {
		t.Fatalf("failed: %+v", res.Failed)
	}
	if got := fc.Repos()["team/app"]; len(got) != 1 || got[0].Tag != "old" {
		t.Fatalf("repos after cleanup: %+v", got)
	}

	gc, err := c.GarbageCollect(ctx, true)
	if err != nil || !gc.Started {
		t.Fatalf("gc = %+v, %v", gc, err)
	}
	if !reflect.DeepEqual(fc.GCCalls, []string{"true"}) {
		t.Fatalf("gc calls: %v", fc.GCCalls)
	}
	fc.GCConflict = true
	if _, err := c.GarbageCollect(ctx, false); err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("expected busy error, got %v", err)
	}
}

func TestContainerGCErrorStatus(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.GCConflict = true
	c := newContainerClient(t, fc, "")
	_, err := c.GarbageCollect(context.Background(), false)
	if !errors.Is(err, ErrGCInProgress) {
		t.Fatalf("want ErrGCInProgress, got %v", err)
	}
}

func TestContainerReadOnly(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	c := newContainerClient(t, fc, "", func(o *Options) { o.ReadOnly = true })
	ctx := context.Background()
	if _, err := c.Cleanup(ctx, "x", nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := c.GarbageCollect(ctx, false); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("gc: %v", err)
	}
}

func TestContainerUnsupported(t *testing.T) {
	o := Options{Name: "plain", URL: "http://x", Timeout: time.Second}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.HasContainerAPI() {
		t.Fatal("HasContainerAPI on plain client")
	}
	if _, err := c.Cleanup(context.Background(), "a", nil); !errors.Is(err, ErrContainerAPIUnsupported) {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := c.GarbageCollect(context.Background(), false); !errors.Is(err, ErrContainerAPIUnsupported) {
		t.Fatalf("gc: %v", err)
	}
}

func TestContainerStaticToken(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.Seed(map[string][]registrytest.CTag{"a": {{Tag: "v1"}}})
	c, err := New(Options{
		Name: "sel", URL: "http://docker.invalid", Timeout: 10 * time.Second,
		ContainerAPI: &ContainerAPIOptions{URL: fc.URL(), Registry: "test-registry", Token: fc.Token},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fc.Issues != 0 {
		t.Fatalf("static token must not hit identity, issues=%d", fc.Issues)
	}
}

func TestContainerSoftParsing(t *testing.T) {
	// parseObjectList: верхнеуровневый массив, {"items": [...]}, {"key": {"items": [...]}}
	cases := []struct {
		in   string
		keys []string
		want int
	}{
		{`[{"name":"a"}]`, []string{"x"}, 1},
		{`{"items":[{"name":"a"},{"name":"b"}]}`, []string{"images", "items"}, 2},
		{`{"repositories":{"items":[{"name":"a"}]}}`, []string{"repositories"}, 1},
		{``, []string{"x"}, 0},
	}
	for _, tc := range cases {
		got, err := parseObjectList([]byte(tc.in), tc.keys...)
		if err != nil || len(got) != tc.want {
			t.Errorf("%q: got %d, %v; want %d", tc.in, len(got), err, tc.want)
		}
	}
	// parseNameList: массив строк и массив объектов
	if n, err := parseNameList([]byte(`["a","b"]`), "repositories"); err != nil || !reflect.DeepEqual(n, []string{"a", "b"}) {
		t.Errorf("string array: %v, %v", n, err)
	}
	if n, err := parseNameList([]byte(`{"repositories":[{"name":"a"}]}`), "repositories"); err != nil || !reflect.DeepEqual(n, []string{"a"}) {
		t.Errorf("object array: %v, %v", n, err)
	}
}

func TestNewContainerAPIErrors(t *testing.T) {
	if _, err := newContainerAPI(ContainerAPIOptions{URL: "ftp://x", Registry: "r", Token: "t"}, http.DefaultClient, ""); err == nil {
		t.Fatal("bad scheme must fail")
	}
	if _, err := newContainerAPI(ContainerAPIOptions{URL: "http://x", Registry: "r"}, http.DefaultClient, ""); err == nil {
		t.Fatal("no auth must fail")
	}
}

func TestContainerEscapePath(t *testing.T) {
	c, err := newContainerAPI(ContainerAPIOptions{URL: "https://cr.example/api", Registry: "r", Token: "t"}, http.DefaultClient, "")
	if err != nil {
		t.Fatal(err)
	}
	// apiPath — литералы эндпоинта и id; query кодируется отдельно.
	got := c.apiPath([]string{"v1", "registries", "id", "repositories"}, url.Values{"short": {"true"}})
	if got != "https://cr.example/api/v1/registries/id/repositories?short=true" {
		t.Fatalf("apiPath = %s", got)
	}
	// repoPath кодирует слэш имени как %2F (иначе маршрут {name} разбивается и даёт 404).
	if p := repoPath(got[:strings.IndexByte(got, '?')], "charts/xkdp-hb"); p != "https://cr.example/api/v1/registries/id/repositories/charts%2Fxkdp-hb" {
		t.Fatalf("repoPath = %s", p)
	}
	if p := repoPath("http://x/v2/registries/id/repositories", "a b/c"); !strings.HasSuffix(p, "/a%20b%2Fc") {
		t.Fatalf("repoPath escape = %s", p)
	}
}

// TestContainerNestedRepoPath — регрессия: имя репозитория со слэшем
// (charts/xkdp-hb) должно уходить провайдеру закодированным как %2F и
// находиться в фейке по исходному (раскодированному) пути.
func TestContainerNestedRepoPath(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.Seed(map[string][]registrytest.CTag{
		"team/app": {{Tag: "v1", Digest: "sha256:1"}, {Tag: "v2", Digest: "sha256:2"}},
	})
	c := newContainerClient(t, fc, "")
	ctx := context.Background()

	tags, err := c.Tags(ctx, "team/app")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tags, []string{"v1", "v2"}) {
		t.Fatalf("tags = %v", tags)
	}
	if _, err := c.DeleteTag(ctx, "team/app", "v1"); err != nil {
		t.Fatal(err)
	}
	if got := fc.Repos()["team/app"]; len(got) != 1 || got[0].Tag != "v2" {
		t.Fatalf("after delete: %+v", got)
	}
	raw := fc.Paths()
	for _, u := range raw {
		if strings.Contains(u, "team/app") {
			t.Fatalf("path went unescaped: %q", u)
		}
	}
}

// TestContainerChartTags — Helm-чарт: …/images отвечает 404 (образов нет), а
// теги берутся из v1 …/tags; удаление тега идёт через v1.
func TestContainerChartTags(t *testing.T) {
	fc := registrytest.NewContainer()
	defer fc.Close()
	fc.ChartRepos["charts/app"] = []string{"0.1.0", "0.1.1"}
	c := newContainerClient(t, fc, "")
	ctx := context.Background()

	tags, err := c.Tags(ctx, "charts/app")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tags, []string{"0.1.0", "0.1.1"}) {
		t.Fatalf("chart tags = %v", tags)
	}
	if _, err := c.DeleteTag(ctx, "charts/app", "0.1.0"); err != nil {
		t.Fatal(err)
	}
	if got := fc.ChartRepos["charts/app"]; len(got) != 1 || got[0] != "0.1.1" {
		t.Fatalf("chart tags after delete: %v", got)
	}
	// Смешанный каталог: чарты и образы вместе.
	repos, err := c.Catalog(ctx)
	if err != nil || !reflect.DeepEqual(repos, []string{"charts/app"}) {
		t.Fatalf("catalog = %v, %v", repos, err)
	}
}
