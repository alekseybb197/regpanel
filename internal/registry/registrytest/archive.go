package registrytest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

type tarBuilder struct {
	buf bytes.Buffer
	tw  *tar.Writer
}

func newTar() *tarBuilder {
	t := &tarBuilder{}
	t.tw = tar.NewWriter(&t.buf)
	return t
}

func (t *tarBuilder) add(name string, b []byte) {
	_ = t.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
	_, _ = t.tw.Write(b)
}

func (t *tarBuilder) save(path string) error {
	if err := t.tw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, t.buf.Bytes(), 0o600)
}

// BuildDockerArchive создаёт архив в формате классического `docker save`
// с несжатыми случайными слоями. Возвращает digest конфигурации.
func BuildDockerArchive(path, repoTag, arch string, layers int) (string, error) {
	t := newTar()
	var diffIDs, paths []string
	for i := 0; i < layers; i++ {
		l := randomLayer(fmt.Sprintf("layer-%d.bin", i), 4096+i*512)
		p := fmt.Sprintf("%064x/layer.tar", i+1)
		t.add(p, l)
		diffIDs = append(diffIDs, sha(l))
		paths = append(paths, p)
	}
	cfg, _ := json.Marshal(map[string]any{
		"architecture": arch, "os": "linux", "created": "2026-01-01T00:00:00Z",
		"config": map[string]any{"Cmd": []string{"/layer-0.bin"}, "Labels": map[string]string{"e2e": "true"}},
		"rootfs": map[string]any{"type": "layers", "diff_ids": diffIDs},
	})
	cfgName := strings.TrimPrefix(sha(cfg), "sha256:") + ".json"
	t.add(cfgName, cfg)
	man, _ := json.Marshal([]map[string]any{{"Config": cfgName, "RepoTags": []string{repoTag}, "Layers": paths}})
	t.add("manifest.json", man)
	return sha(cfg), t.save(path)
}

// BuildOCILayout создаёт OCI Image Layout с multi-platform индексом
// (gzip-слои). Возвращает digest индекса и digest-ы манифестов по архитектурам.
func BuildOCILayout(path, refName string, arches ...string) (string, map[string]string, error) {
	t := newTar()
	t.add("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	blob := func(b []byte) string {
		d := sha(b)
		t.add("blobs/sha256/"+strings.TrimPrefix(d, "sha256:"), b)
		return d
	}
	perArch := map[string]string{}
	var ms []map[string]any
	for _, a := range arches {
		raw := randomLayer("arch-"+a+".txt", 2048)
		gz := gzipBytes(raw)
		ld := blob(gz)
		cfg, _ := json.Marshal(map[string]any{
			"architecture": a, "os": "linux",
			"rootfs": map[string]any{"type": "layers", "diff_ids": []string{sha(raw)}},
		})
		cd := blob(cfg)
		man, _ := json.Marshal(map[string]any{
			"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
			"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": cd, "size": len(cfg)},
			"layers": []map[string]any{{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": ld, "size": len(gz)}},
		})
		md := blob(man)
		perArch[a] = md
		ms = append(ms, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": md, "size": len(man),
			"platform": map[string]string{"os": "linux", "architecture": a},
		})
	}
	ix, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": ms})
	id := blob(ix)
	top, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{{
			"mediaType": "application/vnd.oci.image.index.v1+json", "digest": id, "size": len(ix),
			"annotations": map[string]string{"org.opencontainers.image.ref.name": refName},
		}},
	})
	t.add("index.json", top)
	return id, perArch, t.save(path)
}
