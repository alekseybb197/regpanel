package registry

import (
	"context"
	"errors"
	"testing"

	"github.com/alekseybb197/regpanel/internal/registry/registrytest"
)

func copyClients(t *testing.T) (src *registrytest.Registry, dst *registrytest.Registry, sc, dc *Client) {
	t.Helper()
	src = registrytest.New(registrytest.AuthNone)
	dst = registrytest.New(registrytest.AuthNone)
	t.Cleanup(func() { src.Close(); dst.Close() })
	return src, dst, newClient(t, src), newClient(t, dst)
}

// TestCopyImage — копирование обычного образа: digest сохраняется, повтор
// пропускает все блобы (BlobsSkipped), а не скачивает их заново.
func TestCopyImage(t *testing.T) {
	src, dst, sc, dc := copyClients(t)
	img := src.SeedImage("team/app", "1.0", "amd64", 2)
	ctx := context.Background()

	res, err := CopyImage(ctx, sc, "team/app", "1.0", dc, CopyOptions{TargetRepo: "mirror/app", TargetTag: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != img.Digest {
		t.Fatalf("digest = %s, want %s", res.Digest, img.Digest)
	}
	if res.MediaType != MediaTypeOCIManifest {
		t.Fatalf("mediaType = %s", res.MediaType)
	}
	// config + 2 слоя
	if res.BlobsPushed != 3 || res.BlobsSkipped != 0 {
		t.Fatalf("pushed=%d skipped=%d, want 3/0", res.BlobsPushed, res.BlobsSkipped)
	}
	if res.BytesPushed <= 0 {
		t.Fatalf("bytesPushed = %d", res.BytesPushed)
	}
	if dg, ok := dst.HasTag("mirror/app", "v1"); !ok || dg != img.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}
	if n := dst.RepoBlobCount("mirror/app"); n != 3 {
		t.Fatalf("target blob count = %d, want 3", n)
	}

	// Повтор: всё уже есть в приёмнике.
	res2, err := CopyImage(ctx, sc, "team/app", "1.0", dc, CopyOptions{TargetRepo: "mirror/app", TargetTag: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.BlobsPushed != 0 || res2.BlobsSkipped != 3 {
		t.Fatalf("repeat: pushed=%d skipped=%d, want 0/3", res2.BlobsPushed, res2.BlobsSkipped)
	}
	if dg, ok := dst.HasTag("mirror/app", "v2"); !ok || dg != img.Digest {
		t.Fatalf("second tag: %s %v", dg, ok)
	}
}

// TestCopyIndex — весь multi-platform индекс: дочерние манифесты и индекс
// переносятся, digest индекса сохраняется.
func TestCopyIndex(t *testing.T) {
	src, dst, sc, dc := copyClients(t)
	ixDigest, imgs := src.SeedIndex("team/app", "multi", "amd64", "arm64")
	ctx := context.Background()

	res, err := CopyImage(ctx, sc, "team/app", "multi", dc, CopyOptions{TargetRepo: "team/app", TargetTag: "multi"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != ixDigest || res.MediaType != MediaTypeOCIIndex {
		t.Fatalf("digest=%s mediaType=%s", res.Digest, res.MediaType)
	}
	if dg, ok := dst.HasTag("team/app", "multi"); !ok || dg != ixDigest {
		t.Fatalf("target index tag: %s %v", dg, ok)
	}
	// Каждый дочерний манифест должен присутствовать по своему digest.
	for arch, img := range imgs {
		if _, err := dc.GetManifest(ctx, "team/app", img.Digest); err != nil {
			t.Fatalf("child %s (%s): %v", arch, img.Digest, err)
		}
	}
	// 2 платформы × (config + 2 слоя).
	if res.BlobsPushed != 6 {
		t.Fatalf("blobsPushed = %d, want 6", res.BlobsPushed)
	}
}

// TestCopyPlatform — выбор одной платформы из индекса: под целевым тегом
// оказывается манифест платформы, а не индекс.
func TestCopyPlatform(t *testing.T) {
	src, dst, sc, dc := copyClients(t)
	_, imgs := src.SeedIndex("team/app", "multi", "amd64", "arm64")
	ctx := context.Background()
	plat, err := ParsePlatform("linux/arm64")
	if err != nil {
		t.Fatal(err)
	}

	res, err := CopyImage(ctx, sc, "team/app", "multi", dc, CopyOptions{
		TargetRepo: "team/app", TargetTag: "arm", Platform: plat,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := imgs["arm64"]
	if res.Digest != want.Digest || res.MediaType != MediaTypeOCIManifest {
		t.Fatalf("digest=%s mediaType=%s, want %s %s", res.Digest, res.MediaType, want.Digest, MediaTypeOCIManifest)
	}
	if dg, ok := dst.HasTag("team/app", "arm"); !ok || dg != want.Digest {
		t.Fatalf("target tag: %s %v", dg, ok)
	}
}

// TestCopyPlatformMissing — запрошенной платформы нет в индексе.
func TestCopyPlatformMissing(t *testing.T) {
	src, _, sc, dc := copyClients(t)
	src.SeedIndex("team/app", "multi", "amd64")
	plat, _ := ParsePlatform("linux/s390x")
	_, err := CopyImage(context.Background(), sc, "team/app", "multi", dc, CopyOptions{
		TargetRepo: "team/app", TargetTag: "x", Platform: plat,
	})
	if err == nil {
		t.Fatal("expected error for missing platform")
	}
}

// TestCopyReadOnlyTarget — приёмник только для чтения.
func TestCopyReadOnlyTarget(t *testing.T) {
	src, dst, sc, _ := copyClients(t)
	src.SeedImage("team/app", "1.0", "amd64", 1)
	dc := newClient(t, dst, func(o *Options) { o.ReadOnly = true })

	_, err := CopyImage(context.Background(), sc, "team/app", "1.0", dc, CopyOptions{TargetRepo: "team/app", TargetTag: "1.0"})
	if !errors.Is(err, ErrReadOnly) {
		t.Fatalf("err = %v, want ErrReadOnly", err)
	}
}

// TestCopySameRegistryRetag — источник и приёмник совпадают: копируются только
// манифесты, все блобы уже на месте.
func TestCopySameRegistryRetag(t *testing.T) {
	src, _, sc, _ := copyClients(t)
	img := src.SeedImage("team/app", "1.0", "amd64", 2)

	res, err := CopyImage(context.Background(), sc, "team/app", "1.0", sc, CopyOptions{TargetRepo: "team/app", TargetTag: "stable"})
	if err != nil {
		t.Fatal(err)
	}
	if res.BlobsPushed != 0 || res.BlobsSkipped != 3 {
		t.Fatalf("pushed=%d skipped=%d, want 0/3", res.BlobsPushed, res.BlobsSkipped)
	}
	if dg, ok := src.HasTag("team/app", "stable"); !ok || dg != img.Digest {
		t.Fatalf("retag: %s %v", dg, ok)
	}
}

// TestCopyByDigest — источник по digest.
func TestCopyByDigest(t *testing.T) {
	src, dst, sc, dc := copyClients(t)
	img := src.SeedImage("team/app", "1.0", "amd64", 1)

	res, err := CopyImage(context.Background(), sc, "team/app", img.Digest, dc, CopyOptions{TargetRepo: "team/app", TargetTag: "by-digest"})
	if err != nil {
		t.Fatal(err)
	}
	if dg, ok := dst.HasTag("team/app", "by-digest"); !ok || dg != img.Digest || res.Digest != img.Digest {
		t.Fatalf("tag=%s res=%s want=%s (ok=%v)", dg, res.Digest, img.Digest, ok)
	}
}
