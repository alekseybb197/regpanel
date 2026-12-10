package registry

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// ExportOptions — параметры выгрузки образа.
type ExportOptions struct {
	// Platform — платформа для multi-arch образов (nil — платформа хоста).
	Platform *Platform
	// RepoTag — имя для `docker load` (host/repo:tag). По умолчанию строится из ссылки,
	// если она является тегом.
	RepoTag string
	// Progress — необязательный обработчик прогресса.
	Progress func(ProgressEvent)
}

// ProgressEvent — событие прогресса экспорта/импорта.
type ProgressEvent struct {
	Stage  string `json:"stage"` // resolve | blob | manifest | done | skip
	Digest string `json:"digest,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// ExportResult — итог выгрузки.
type ExportResult struct {
	Digest    string `json:"digest"`
	MediaType string `json:"mediaType"`
	Platform  string `json:"platform,omitempty"`
	Layers    int    `json:"layers"`
	Bytes     int64  `json:"bytes"`
	RepoTag   string `json:"repoTag,omitempty"`
}

// ResolvedImage — манифест образа после выбора платформы.
type ResolvedImage struct {
	Manifest *Manifest
	Image    *ImageManifest
	Platform string
}

// ResolveImage получает манифест по ссылке и, если это индекс, выбирает платформу.
func (c *Client) ResolveImage(ctx context.Context, repo, ref string, platform *Platform) (*ResolvedImage, error) {
	m, err := c.GetManifest(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	plat := ""
	if IsIndex(m.MediaType) {
		ix, err := m.ParseIndex()
		if err != nil {
			return nil, err
		}
		if platform == nil {
			platform = DefaultPlatform()
		}
		d, err := ix.SelectPlatform(platform)
		if err != nil {
			return nil, err
		}
		plat = d.Platform.String()
		if m, err = c.GetManifest(ctx, repo, d.Digest); err != nil {
			return nil, err
		}
	}
	if !IsImageManifest(m.MediaType) {
		return nil, fmt.Errorf("unsupported manifest type %s (only OCI / Docker schema2 images can be exported)", m.MediaType)
	}
	im, err := m.ParseImage()
	if err != nil {
		return nil, err
	}
	return &ResolvedImage{Manifest: m, Image: im, Platform: plat}, nil
}

func blobPath(digest string) string {
	alg, hex, _ := strings.Cut(digest, ":")
	return "blobs/" + alg + "/" + hex
}

// ExportImage выгружает образ в tar-архив, совместимый одновременно с OCI Image Layout
// (index.json, oci-layout, blobs/) и с `docker load` (manifest.json, Docker ≥ 25 формат).
// Данные пишутся потоково; каждый блоб проверяется по digest и размеру.
//
// Если ошибка возникла после начала записи, архив в w будет неполным — вызывающий
// должен прервать передачу (например, оборвать HTTP-ответ).
func (c *Client) ExportImage(ctx context.Context, repo, ref string, w io.Writer, o ExportOptions) (*ExportResult, error) {
	progress := o.Progress
	if progress == nil {
		progress = func(ProgressEvent) {}
	}
	ri, err := c.ResolveImage(ctx, repo, ref, o.Platform)
	if err != nil {
		return nil, err
	}
	m, im := ri.Manifest, ri.Image
	progress(ProgressEvent{Stage: "resolve", Digest: m.Digest})

	cfgRaw, err := c.GetBlobBytes(ctx, repo, im.Config.Digest, 32<<20)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	res := &ExportResult{Digest: m.Digest, MediaType: m.MediaType, Platform: ri.Platform, Layers: len(im.Layers)}
	var repoTags []string
	annotations := map[string]string{}
	switch {
	case o.RepoTag != "":
		res.RepoTag = o.RepoTag
	case !strings.Contains(ref, ":"):
		res.RepoTag = c.PullHost() + "/" + repo + ":" + ref
	}
	if res.RepoTag != "" {
		repoTags = []string{res.RepoTag}
		annotations["io.containerd.image.name"] = res.RepoTag
		if i := strings.LastIndexByte(res.RepoTag, ':'); i > strings.LastIndexByte(res.RepoTag, '/') {
			annotations["org.opencontainers.image.ref.name"] = res.RepoTag[i+1:]
		}
	}
	index := Index{
		SchemaVersion: 2,
		MediaType:     MediaTypeOCIIndex,
		Manifests: []Descriptor{{
			MediaType:   m.MediaType,
			Digest:      m.Digest,
			Size:        int64(len(m.Raw)),
			Annotations: annotations,
		}},
	}
	layerPaths := make([]string, len(im.Layers))
	for i, l := range im.Layers {
		layerPaths[i] = blobPath(l.Digest)
	}
	dockerManifest := []map[string]any{{
		"Config":   blobPath(im.Config.Digest),
		"RepoTags": repoTags,
		"Layers":   layerPaths,
	}}

	tw := tar.NewWriter(w)
	epoch := time.Unix(0, 0)
	writeFile := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: epoch, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		res.Bytes += int64(len(data))
		return err
	}
	writeDir := func(name string) error {
		return tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, ModTime: epoch, Typeflag: tar.TypeDir, Format: tar.FormatPAX})
	}
	ixRaw, _ := json.Marshal(index)
	dmRaw, _ := json.Marshal(dockerManifest)
	for _, step := range []func() error{
		func() error { return writeFile("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)) },
		func() error { return writeFile("index.json", ixRaw) },
		func() error { return writeFile("manifest.json", dmRaw) },
		func() error { return writeDir("blobs/") },
		func() error { return writeDir("blobs/" + strings.SplitN(m.Digest, ":", 2)[0] + "/") },
		func() error { return writeFile(blobPath(m.Digest), m.Raw) },
		func() error { return writeFile(blobPath(im.Config.Digest), cfgRaw) },
	} {
		if err := step(); err != nil {
			return nil, err
		}
	}
	written := map[string]bool{m.Digest: true, im.Config.Digest: true}
	for _, l := range im.Layers {
		if written[l.Digest] {
			continue
		}
		written[l.Digest] = true
		if err := c.copyBlobToTar(ctx, tw, repo, l, epoch); err != nil {
			return nil, fmt.Errorf("layer %s: %w", l.Digest, err)
		}
		res.Bytes += l.Size
		progress(ProgressEvent{Stage: "blob", Digest: l.Digest, Size: l.Size})
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	progress(ProgressEvent{Stage: "done", Digest: m.Digest, Size: res.Bytes})
	return res, nil
}

func (c *Client) copyBlobToTar(ctx context.Context, tw *tar.Writer, repo string, d Descriptor, mt time.Time) error {
	rc, size, err := c.GetBlob(ctx, repo, d.Digest)
	if err != nil {
		return err
	}
	defer rc.Close()
	if size >= 0 && size != d.Size {
		return fmt.Errorf("registry reports size %d, manifest says %d", size, d.Size)
	}
	if err := tw.WriteHeader(&tar.Header{Name: blobPath(d.Digest), Mode: 0o644, Size: d.Size, ModTime: mt, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
		return err
	}
	// VerifyingReader проверит digest на EOF; tar.Writer проверит точный размер.
	n, err := io.Copy(tw, rc)
	if err != nil {
		return err
	}
	if n != d.Size {
		return fmt.Errorf("short blob: %d of %d bytes", n, d.Size)
	}
	// Дочитываем до EOF, чтобы сработала проверка digest.
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return err
	}
	return nil
}
