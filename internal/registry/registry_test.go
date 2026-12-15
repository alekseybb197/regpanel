package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

func newClient(t *testing.T, fr *registrytest.Registry, mutate ...func(*Options)) *Client {
	t.Helper()
	o := Options{Name: "t", URL: fr.URL(), PageSize: 2, Timeout: 10 * time.Second}
	if fr.Mode != registrytest.AuthNone {
		o.Username, o.Password = fr.Username, fr.Password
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

var modes = map[string]registrytest.AuthMode{"none": registrytest.AuthNone, "basic": registrytest.AuthBasic, "bearer": registrytest.AuthBearer}

func TestCatalogTagsAllAuthModes(t *testing.T) {
	for name, mode := range modes {
		t.Run(name, func(t *testing.T) {
			fr := registrytest.New(mode)
			defer fr.Close()
			for _, r := range []string{"a", "b/c", "d", "e/f/g", "h"} {
				fr.SeedImage(r, "v1", "amd64", 1)
			}
			for _, tg := range []string{"v2", "v3", "latest"} {
				fr.SeedImage("a", tg, "amd64", 1)
			}
			c := newClient(t, fr)
			ctx := context.Background()
			if err := c.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			repos, err := c.Catalog(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(repos, []string{"a", "b/c", "d", "e/f/g", "h"}) {
				t.Fatalf("repos: %v", repos)
			}
			tags, err := c.Tags(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tags, []string{"latest", "v1", "v2", "v3"}) {
				t.Fatalf("tags: %v", tags)
			}
			if _, err := c.Tags(ctx, "missing"); StatusCode(err) != http.StatusNotFound || !HasCode(err, "NAME_UNKNOWN") {
				t.Fatalf("expected 404 NAME_UNKNOWN, got %v", err)
			}
		})
	}
}

// TestConcurrentFirstRequestsBasic — регрессия: два параллельных первых запроса к
// реестру с Basic-аутентификацией. Оба стартуют без кредов и получают 401; когда
// первый выставляет схему basic, второй не должен решить, что креды уже были
// отправлены и отвергнуты (иначе он отдаёт ложный 401 наружу). Раньше признак
// повтора брался из общей схемы, а не из того, что реально ушло в запросе.
func TestConcurrentFirstRequestsBasic(t *testing.T) {
	fr := registrytest.New(registrytest.AuthBasic)
	defer fr.Close()
	fr.SeedImage("app", "v1", "amd64", 1)
	c := newClient(t, fr)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Catalog(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("parallel first catalog request failed: %v", err)
	}
}

func TestBadCredentials(t *testing.T) {
	for _, mode := range []registrytest.AuthMode{registrytest.AuthBasic, registrytest.AuthBearer} {
		fr := registrytest.New(mode)
		c := newClient(t, fr, func(o *Options) { o.Password = "wrong" })
		err := c.Ping(context.Background())
		if StatusCode(err) != http.StatusUnauthorized {
			t.Fatalf("mode %d: expected 401, got %v", mode, err)
		}
		fr.Close()
	}
}

func TestBearerTokenCached(t *testing.T) {
	fr := registrytest.New(registrytest.AuthBearer)
	defer fr.Close()
	fr.SeedImage("app", "v1", "amd64", 1)
	c := newClient(t, fr)
	for i := 0; i < 5; i++ {
		if _, err := c.GetManifest(context.Background(), "app", "v1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := fr.Requests["token"]; n != 1 {
		t.Fatalf("expected 1 token request, got %d", n)
	}
}

func TestManifestAndIndex(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	img := fr.SeedImage("app", "v1", "amd64", 2)
	ixDigest, imgs := fr.SeedIndex("multi", "latest", "amd64", "arm64")
	c := newClient(t, fr)
	ctx := context.Background()

	m, err := c.GetManifest(ctx, "app", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Digest != img.Digest || m.MediaType != MediaTypeOCIManifest {
		t.Fatalf("manifest: %s %s", m.Digest, m.MediaType)
	}
	im, err := m.ParseImage()
	if err != nil || len(im.Layers) != 2 {
		t.Fatalf("parse: %v", err)
	}
	if _, err := c.GetManifest(ctx, "app", img.Digest); err != nil {
		t.Fatalf("by digest: %v", err)
	}
	if _, err := c.GetManifest(ctx, "app", "../x"); err == nil {
		t.Fatal("invalid ref must fail")
	}
	d, err := c.HeadManifest(ctx, "multi", "latest")
	if err != nil || d.Digest != ixDigest {
		t.Fatalf("head: %+v %v", d, err)
	}
	ri, err := c.ResolveImage(ctx, "multi", "latest", &Platform{OS: "linux", Architecture: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if ri.Manifest.Digest != imgs["arm64"].Digest || ri.Platform != "linux/arm64" {
		t.Fatalf("resolve: %s %s", ri.Manifest.Digest, ri.Platform)
	}
	if _, err := c.ResolveImage(ctx, "multi", "latest", &Platform{OS: "linux", Architecture: "s390x"}); err == nil || !strings.Contains(err.Error(), "available") {
		t.Fatalf("expected platform error, got %v", err)
	}
	cfg, err := c.GetBlobBytes(ctx, "app", img.ConfigDigest, 1<<20)
	if err != nil || !bytes.Equal(cfg, img.Config) {
		t.Fatalf("config blob: %v", err)
	}
}

func TestVerifyingReader(t *testing.T) {
	data := []byte("hello")
	good := DigestBytes("sha256", data)
	for _, tc := range []struct {
		digest string
		size   int64
		ok     bool
	}{
		{good, 5, true}, {good, -1, true}, {good, 4, false}, {good, 6, false},
		{DigestBytes("sha256", []byte("other")), 5, false},
	} {
		vr, err := NewVerifyingReader(io.NopCloser(bytes.NewReader(data)), tc.digest, tc.size)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(vr)
		if (err == nil) != tc.ok {
			t.Errorf("%+v: err=%v", tc, err)
		}
	}
}

func TestParseReference(t *testing.T) {
	dg := "sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		in   string
		want Reference
		err  bool
	}{
		{"app", Reference{Repository: "app", Tag: "latest"}, false},
		{"a/b:v1.2", Reference{Repository: "a/b", Tag: "v1.2"}, false},
		{"a/b@" + dg, Reference{Repository: "a/b", Digest: dg}, false},
		{"a:v1@" + dg, Reference{Repository: "a", Tag: "v1", Digest: dg}, false},
		{"A/b", Reference{}, true},
		{"a/../b", Reference{}, true},
		{"a@sha256:xyz", Reference{}, true},
		{"a:-bad", Reference{}, true},
	}
	for _, tc := range cases {
		got, err := ParseReference(tc.in, "latest")
		if (err != nil) != tc.err || (!tc.err && got != tc.want) {
			t.Errorf("%s: got %+v %v", tc.in, got, err)
		}
	}
	if _, err := ParseReference("app", ""); !errors.Is(err, ErrNoTag) {
		t.Errorf("expected ErrNoTag, got %v", err)
	}
}

func TestParseChallenges(t *testing.T) {
	chs := ParseChallenges(`Bearer realm="https://auth.example.com/token",service="registry.example.com",scope="repository:a/b:pull,push", Basic realm="x\"y"`)
	if len(chs) != 2 || chs[0].Scheme != "bearer" || chs[0].Params["scope"] != "repository:a/b:pull,push" || chs[0].Params["service"] != "registry.example.com" {
		t.Fatalf("got %+v", chs)
	}
	if chs[1].Scheme != "basic" || chs[1].Params["realm"] != `x"y` {
		t.Fatalf("basic: %+v", chs[1])
	}
}

func TestNextLinkForeignHost(t *testing.T) {
	c, _ := New(Options{Name: "x", URL: "https://reg.example.com"})
	if _, err := c.nextLink(`<https://evil.example.com/v2/_catalog?last=a>; rel="next"`); err == nil {
		t.Fatal("foreign host must be rejected")
	}
	u, err := c.nextLink(`</v2/_catalog?n=2&last=a>; rel="next"`)
	if err != nil || u != "https://reg.example.com/v2/_catalog?n=2&last=a" {
		t.Fatalf("got %q %v", u, err)
	}
}

func TestPlatformMatch(t *testing.T) {
	p := &Platform{OS: "linux", Architecture: "arm64"}
	if !p.Matches(&Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}) || !p.Matches(&Platform{OS: "linux", Architecture: "arm64"}) {
		t.Fatal("arm64 must match v8")
	}
	if p.Matches(&Platform{OS: "linux", Architecture: "amd64"}) {
		t.Fatal("arch mismatch")
	}
	if _, err := ParsePlatform("linux"); err == nil {
		t.Fatal("must fail")
	}
}

// --- экспорт / импорт ---------------------------------------------------------

func exportToFile(t *testing.T, c *Client, repo, ref string, p *Platform) (string, *ExportResult) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "img.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	res, err := c.ExportImage(context.Background(), repo, ref, f, ExportOptions{Platform: p})
	if err != nil {
		t.Fatal(err)
	}
	return path, res
}

func tarEntries(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[h.Name] = b
	}
}

func TestExportLayoutAndRoundtrip(t *testing.T) {
	src := registrytest.New(registrytest.AuthBasic)
	defer src.Close()
	dst := registrytest.New(registrytest.AuthBearer)
	defer dst.Close()
	img := src.SeedImage("team/app", "v1", "amd64", 3)

	cs, cd := newClient(t, src), newClient(t, dst)
	path, res := exportToFile(t, cs, "team/app", "v1", nil)
	if res.Digest != img.Digest || res.Layers != 3 || res.RepoTag != src.Host()+"/team/app:v1" {
		t.Fatalf("export result: %+v", res)
	}
	ents := tarEntries(t, path)
	for _, n := range []string{"oci-layout", "index.json", "manifest.json", blobPath(img.Digest), blobPath(img.ConfigDigest)} {
		if _, ok := ents[n]; !ok {
			t.Fatalf("missing %s in archive", n)
		}
	}
	var dm []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(ents["manifest.json"], &dm); err != nil || len(dm) != 1 || len(dm[0].Layers) != 3 || dm[0].RepoTags[0] != res.RepoTag {
		t.Fatalf("manifest.json: %s", ents["manifest.json"])
	}
	for i, l := range img.Layers {
		if !bytes.Equal(ents[dm[0].Layers[i]], l) {
			t.Fatalf("layer %d content mismatch", i)
		}
	}

	ir, err := cd.ImportImage(context.Background(), path, ImportOptions{Repository: "copy/app", Tag: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	if ir.Format != "oci-layout" || ir.Digest != img.Digest || ir.BlobsPushed != 4 {
		t.Fatalf("import result: %+v", ir)
	}
	if dg, ok := dst.HasTag("copy/app", "v2"); !ok || dg != img.Digest {
		t.Fatal("tag not created in destination")
	}
	// Повторный импорт — все блобы уже есть.
	ir2, err := cd.ImportImage(context.Background(), path, ImportOptions{Repository: "copy/app", Tag: "v3"})
	if err != nil || ir2.BlobsSkipped != 4 || ir2.BlobsPushed != 0 {
		t.Fatalf("second import: %+v %v", ir2, err)
	}
}

func TestExportIndexPlatformAndDigestRef(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	_, imgs := fr.SeedIndex("multi", "latest", "amd64", "arm64")
	c := newClient(t, fr)
	_, res := exportToFile(t, c, "multi", "latest", &Platform{OS: "linux", Architecture: "arm64"})
	if res.Digest != imgs["arm64"].Digest || res.Platform != "linux/arm64" {
		t.Fatalf("got %+v", res)
	}
	path, res := exportToFile(t, c, "multi", imgs["amd64"].Digest, nil)
	if res.RepoTag != "" {
		t.Fatalf("digest export must not have RepoTag: %+v", res)
	}
	var dm []map[string]any
	_ = json.Unmarshal(tarEntries(t, path)["manifest.json"], &dm)
	if dm[0]["RepoTags"] != nil {
		t.Fatalf("RepoTags must be null: %v", dm[0]["RepoTags"])
	}
}

// buildDockerArchive собирает архив в формате классического `docker save`
// (несжатые слои, symlink для дубликата слоя).
func buildDockerArchive(t *testing.T, gz bool) (string, []byte) {
	t.Helper()
	l1 := registrytest.RandomLayer("a.txt", 2000)
	l2 := registrytest.RandomLayer("b.txt", 3000)
	cfg, _ := json.Marshal(map[string]any{
		"architecture": "amd64", "os": "linux",
		"rootfs": map[string]any{"type": "layers", "diff_ids": []string{DigestBytes("sha256", l1), DigestBytes("sha256", l2), DigestBytes("sha256", l1)}},
	})
	man, _ := json.Marshal([]map[string]any{{
		"Config": "cfg.json", "RepoTags": []string{"example.com/app:1.0"},
		"Layers": []string{"aaa/layer.tar", "bbb/layer.tar", "ccc/layer.tar"},
	}})
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, b []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(b)
	}
	add("manifest.json", man)
	add("cfg.json", cfg)
	add("aaa/layer.tar", l1)
	add("bbb/layer.tar", l2)
	_ = tw.WriteHeader(&tar.Header{Name: "ccc/layer.tar", Typeflag: tar.TypeSymlink, Linkname: "../aaa/layer.tar"})
	_ = tw.Close()
	data := buf.Bytes()
	if gz {
		var z bytes.Buffer
		zw := gzip.NewWriter(&z)
		_, _ = zw.Write(data)
		_ = zw.Close()
		data = z.Bytes()
	}
	path := filepath.Join(t.TempDir(), "docker.tar")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, cfg
}

func TestImportDockerArchive(t *testing.T) {
	for _, gz := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%v", gz), func(t *testing.T) {
			fr := registrytest.New(registrytest.AuthBasic)
			defer fr.Close()
			path, cfg := buildDockerArchive(t, gz)
			c := newClient(t, fr)
			res, err := c.ImportImage(context.Background(), path, ImportOptions{Repository: "imported", Tag: "1.0", SourceRef: "app:1.0", TempDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if res.Format != "docker-archive" || res.BlobsPushed != 3 || res.BlobsSkipped != 1 {
				t.Fatalf("result: %+v", res)
			}
			m, err := c.GetManifest(context.Background(), "imported", "1.0")
			if err != nil {
				t.Fatal(err)
			}
			im, _ := m.ParseImage()
			if len(im.Layers) != 3 || im.Layers[0].MediaType != MediaTypeOCILayer || im.Config.Digest != DigestBytes("sha256", cfg) {
				t.Fatalf("manifest: %s", m.Raw)
			}
		})
	}
}

// TestImportImageFromArchiveFile проверяет импорт из уже открытого *os.File
// (путь вызывающего, например os.Root в MCP): archivePath игнорируется, файл
// остаётся во владении вызывающего.
func TestImportImageFromArchiveFile(t *testing.T) {
	fr := registrytest.New(registrytest.AuthBasic)
	defer fr.Close()
	path, _ := buildDockerArchive(t, false)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := newClient(t, fr)
	res, err := c.ImportImage(context.Background(), "/nonexistent/ignored.tar",
		ImportOptions{Repository: "opened", Tag: "1.0", SourceRef: "app:1.0", TempDir: t.TempDir(), Archive: f})
	if err != nil {
		t.Fatal(err)
	}
	if res.Format != "docker-archive" || res.Reference != "opened:1.0" {
		t.Fatalf("result: %+v", res)
	}
	if _, err := c.GetManifest(context.Background(), "opened", "1.0"); err != nil {
		t.Fatal(err)
	}
}

func TestImportErrors(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	c := newClient(t, fr)
	dir := t.TempDir()
	mk := func(name string, entries map[string]string, link [2]string) string {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for n, b := range entries {
			_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte(b))
		}
		if link[0] != "" {
			_ = tw.WriteHeader(&tar.Header{Name: link[0], Typeflag: tar.TypeSymlink, Linkname: link[1]})
		}
		_ = tw.Close()
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, buf.Bytes(), 0o600)
		return p
	}
	cases := map[string]string{
		"traversal": mk("t1.tar", map[string]string{"../evil": "x"}, [2]string{}),
		"badlink":   mk("t2.tar", map[string]string{"manifest.json": "[]"}, [2]string{"a", "../../etc/passwd"}),
		"empty":     mk("t3.tar", map[string]string{"foo": "bar"}, [2]string{}),
		"nomanif":   mk("t4.tar", map[string]string{"manifest.json": "[]"}, [2]string{}),
		"badindex":  mk("t5.tar", map[string]string{"index.json": "{"}, [2]string{}),
		"notar":     mk("t6.tar", nil, [2]string{}),
	}
	_ = os.WriteFile(cases["notar"], []byte("this is not a tar archive at all, definitely not"), 0o600)
	for name, p := range cases {
		if _, err := c.ImportImage(context.Background(), p, ImportOptions{Repository: "x", Tag: "y"}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := c.ImportImage(context.Background(), cases["empty"], ImportOptions{Repository: "Bad Repo", Tag: "y"}); err == nil {
		t.Error("invalid repository must fail")
	}
}

func TestReadOnly(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	c := newClient(t, fr, func(o *Options) { o.ReadOnly = true })
	if _, err := c.PutManifest(context.Background(), "a", "b", MediaTypeOCIManifest, []byte("{}")); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly, got %v", err)
	}
	if _, err := c.ImportImage(context.Background(), "/nonexistent", ImportOptions{Repository: "a", Tag: "b"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly, got %v", err)
	}
	if err := c.DeleteManifest(context.Background(), "a", "sha256:"+strings.Repeat("0", 64)); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("DeleteManifest: expected ErrReadOnly, got %v", err)
	}
	if _, err := c.DeleteTag(context.Background(), "a", "b"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("DeleteTag: expected ErrReadOnly, got %v", err)
	}
}

func TestDeleteTagAndManifest(t *testing.T) {
	for name, mode := range modes {
		t.Run(name, func(t *testing.T) {
			fr := registrytest.New(mode)
			defer fr.Close()
			img := fr.SeedImage("app", "v1", "amd64", 1)
			fr.SeedImage("app", "v2", "amd64", 1)
			c := newClient(t, fr)
			ctx := context.Background()

			// Удаление тега резолвится в digest и удаляет манифест.
			dg, err := c.DeleteTag(ctx, "app", "v1")
			if err != nil {
				t.Fatal(err)
			}
			if dg != img.Digest {
				t.Fatalf("DeleteTag digest %s, want %s", dg, img.Digest)
			}
			if _, ok := fr.HasTag("app", "v1"); ok {
				t.Fatal("tag v1 still present")
			}
			if _, ok := fr.HasTag("app", "v2"); !ok {
				t.Fatal("unrelated tag v2 must survive")
			}

			// Удаление манифеста по digest.
			tags, err := c.Tags(ctx, "app")
			if err != nil || len(tags) != 1 || tags[0] != "v2" {
				t.Fatalf("tags after delete: %v %v", tags, err)
			}
			dg2, _ := fr.HasTag("app", "v2")
			if err := c.DeleteManifest(ctx, "app", dg2); err != nil {
				t.Fatal(err)
			}
			if _, ok := fr.HasTag("app", "v2"); ok {
				t.Fatal("tag v2 still present after manifest delete")
			}
			// Повторное удаление — 404.
			if err := c.DeleteManifest(ctx, "app", dg2); StatusCode(err) != http.StatusNotFound {
				t.Fatalf("expected 404 on repeat delete, got %v", err)
			}
			// Удаление несуществующего тега.
			if _, err := c.DeleteTag(ctx, "app", "ghost"); StatusCode(err) != http.StatusNotFound {
				t.Fatalf("expected 404 for missing tag, got %v", err)
			}
		})
	}
}

func TestDeleteDisabledRegistry(t *testing.T) {
	fr := registrytest.New(registrytest.AuthNone)
	defer fr.Close()
	fr.DeleteDisabled = true
	fr.SeedImage("app", "v1", "amd64", 1)
	c := newClient(t, fr)
	_, err := c.DeleteTag(context.Background(), "app", "v1")
	if StatusCode(err) != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 when delete disabled, got %v", err)
	}
	if _, ok := fr.HasTag("app", "v1"); !ok {
		t.Fatal("tag must remain when delete is disabled")
	}
}

func TestDetectMediaType(t *testing.T) {
	if DetectMediaType("application/json", []byte(`{"schemaVersion":2,"manifests":[]}`)) != MediaTypeOCIIndex {
		t.Fatal("index detection")
	}
	if DetectMediaType("", []byte(`{"schemaVersion":2,"config":{}}`)) != MediaTypeOCIManifest {
		t.Fatal("manifest detection")
	}
	if DetectMediaType(MediaTypeDockerManifest+"; charset=utf-8", nil) != MediaTypeDockerManifest {
		t.Fatal("content-type with params")
	}
}
