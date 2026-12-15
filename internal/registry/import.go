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
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ImportOptions — параметры загрузки образа из архива.
type ImportOptions struct {
	Repository string
	Tag        string
	// Platform — выбрать один образ из multi-platform архива.
	Platform *Platform
	// SourceRef — какой образ взять из архива с несколькими образами (тег или полное имя).
	SourceRef string
	// MaxUncompressed — предел распаковки для .tar.gz архивов (защита от zip-бомб).
	MaxUncompressed int64
	// TempDir — каталог для временной распаковки.
	TempDir string
	// Archive — уже открытый архив (например, из os.Root), если вызывающий сам
	// контролирует путь. Если задан, archivePath игнорируется, а файл закрывает
	// вызывающий.
	Archive  *os.File
	Progress func(ProgressEvent)
}

// ImportResult — итог загрузки.
type ImportResult struct {
	Format       string `json:"format"` // oci-layout | docker-archive
	Digest       string `json:"digest"`
	MediaType    string `json:"mediaType"`
	Reference    string `json:"reference"`
	BlobsPushed  int    `json:"blobsPushed"`
	BlobsSkipped int    `json:"blobsSkipped"`
	BytesPushed  int64  `json:"bytesPushed"`
}

// archive — индекс tar-архива: имя → участок файла (без распаковки на диск).
type archive struct {
	f       *os.File
	entries map[string]*io.SectionReader
	links   map[string]string
}

func openArchive(f *os.File) (*archive, error) {
	a := &archive{f: f, entries: map[string]*io.SectionReader{}, links: map[string]string{}}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		name, ok := cleanName(hdr.Name)
		if !ok {
			return nil, fmt.Errorf("archive entry %q escapes archive root", hdr.Name)
		}
		switch hdr.Typeflag {
		//lint:ignore SA1019 TypeRegA встречается в старых архивах docker save
		case tar.TypeReg, tar.TypeRegA:
			// После Next() позиция файла указывает на начало данных записи.
			off, err := f.Seek(0, io.SeekCurrent)
			if err != nil {
				return nil, err
			}
			a.entries[name] = io.NewSectionReader(f, off, hdr.Size)
		case tar.TypeSymlink, tar.TypeLink:
			target := hdr.Linkname
			if hdr.Typeflag == tar.TypeSymlink && !strings.HasPrefix(target, "/") {
				target = path.Join(path.Dir(name), target)
			}
			t, ok := cleanName(target)
			if !ok {
				return nil, fmt.Errorf("archive link %q escapes archive root", hdr.Name)
			}
			a.links[name] = t
		case tar.TypeGNUSparse:
			return nil, fmt.Errorf("sparse entries are not supported (%s)", hdr.Name)
		}
		if len(a.entries)+len(a.links) > 100_000 {
			return nil, errors.New("archive has too many entries")
		}
	}
	return a, nil
}

func cleanName(n string) (string, bool) {
	n = path.Clean(strings.TrimPrefix(n, "/"))
	if n == ".." || strings.HasPrefix(n, "../") {
		return "", false
	}
	return strings.TrimPrefix(n, "./"), true
}

func (a *archive) get(name string) (*io.SectionReader, bool) {
	for i := 0; i < 16; i++ {
		if e, ok := a.entries[name]; ok {
			return io.NewSectionReader(e, 0, e.Size()), true
		}
		t, ok := a.links[name]
		if !ok {
			return nil, false
		}
		name = t
	}
	return nil, false
}

func (a *archive) readSmall(name string, limit int64) ([]byte, error) {
	e, ok := a.get(name)
	if !ok {
		return nil, fmt.Errorf("archive has no %s", name)
	}
	if e.Size() > limit {
		return nil, fmt.Errorf("%s is too large", name)
	}
	return io.ReadAll(e)
}

// ImportImage загружает образ из tar (или tar.gz) архива в формате OCI Image Layout
// или `docker save` и ставит тег opts.Tag в репозитории opts.Repository.
func (c *Client) ImportImage(ctx context.Context, archivePath string, o ImportOptions) (*ImportResult, error) {
	if c.opts.ReadOnly {
		return nil, ErrReadOnly
	}
	if err := ValidateRepository(o.Repository); err != nil {
		return nil, err
	}
	if err := ValidateTag(o.Tag); err != nil {
		return nil, err
	}
	if o.Progress == nil {
		o.Progress = func(ProgressEvent) {}
	}
	f := o.Archive
	if f == nil {
		var err error
		if f, err = os.Open(archivePath); err != nil {
			return nil, err
		}
		defer f.Close()
	} else if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	f, cleanup, err := maybeGunzip(f, o)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	a, err := openArchive(f)
	if err != nil {
		return nil, err
	}
	imp := &importer{c: c, a: a, o: o, res: &ImportResult{Reference: o.Repository + ":" + o.Tag}}
	if _, ok := a.get("index.json"); ok {
		imp.res.Format = "oci-layout"
		err = imp.fromOCILayout(ctx)
	} else if _, ok := a.get("manifest.json"); ok {
		imp.res.Format = "docker-archive"
		err = imp.fromDockerArchive(ctx)
	} else {
		err = errors.New("unrecognized archive: neither index.json (OCI layout) nor manifest.json (docker save) found")
	}
	if err != nil {
		return nil, err
	}
	o.Progress(ProgressEvent{Stage: "done", Digest: imp.res.Digest, Size: imp.res.BytesPushed})
	return imp.res, nil
}

// maybeGunzip распаковывает .tar.gz во временный файл (tar требует произвольного доступа).
func maybeGunzip(f *os.File, o ImportOptions) (*os.File, func(), error) {
	noop := func() {}
	var magic [2]byte
	n, _ := io.ReadFull(f, magic[:])
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, noop, err
	}
	if n < 2 || magic[0] != 0x1f || magic[1] != 0x8b {
		return f, noop, nil
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, noop, err
	}
	defer zr.Close()
	tmp, err := os.CreateTemp(o.TempDir, "regpanel-import-*.tar")
	if err != nil {
		return nil, noop, err
	}
	cleanup := func() { tmp.Close(); os.Remove(tmp.Name()) }
	limit := o.MaxUncompressed
	if limit <= 0 {
		limit = 64 << 30
	}
	written, err := io.Copy(tmp, io.LimitReader(zr, limit+1))
	if err != nil {
		cleanup()
		return nil, noop, fmt.Errorf("decompress archive: %w", err)
	}
	if written > limit {
		cleanup()
		return nil, noop, fmt.Errorf("decompressed archive exceeds %d bytes", limit)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, noop, err
	}
	return tmp, cleanup, nil
}

type importer struct {
	c   *Client
	a   *archive
	o   ImportOptions
	res *ImportResult
}

func (im *importer) pushBlob(ctx context.Context, digest string, src *io.SectionReader) error {
	pushed, err := im.c.PushBlob(ctx, im.o.Repository, digest, src)
	if err != nil {
		return fmt.Errorf("push blob %s: %w", digest, err)
	}
	if pushed {
		im.res.BlobsPushed++
		im.res.BytesPushed += src.Size()
		im.o.Progress(ProgressEvent{Stage: "blob", Digest: digest, Size: src.Size()})
	} else {
		im.res.BlobsSkipped++
		im.o.Progress(ProgressEvent{Stage: "skip", Digest: digest, Size: src.Size()})
	}
	return nil
}

// --- OCI Image Layout ---------------------------------------------------------

func (im *importer) blob(d Descriptor) (*io.SectionReader, error) {
	if err := ValidateDigest(d.Digest); err != nil {
		return nil, err
	}
	e, ok := im.a.get(blobPath(d.Digest))
	if !ok {
		return nil, fmt.Errorf("blob %s is missing in archive", d.Digest)
	}
	if d.Size > 0 && e.Size() != d.Size {
		return nil, fmt.Errorf("blob %s: size %d in archive, %d in descriptor", d.Digest, e.Size(), d.Size)
	}
	return e, nil
}

func (im *importer) manifestBlob(d Descriptor) (*Manifest, error) {
	e, err := im.blob(d)
	if err != nil {
		return nil, err
	}
	if e.Size() > maxManifestSize {
		return nil, fmt.Errorf("manifest %s is too large", d.Digest)
	}
	raw, err := io.ReadAll(e)
	if err != nil {
		return nil, err
	}
	alg, _, _ := strings.Cut(d.Digest, ":")
	if got := DigestBytes(alg, raw); got != d.Digest {
		return nil, fmt.Errorf("manifest digest mismatch in archive: %s != %s", got, d.Digest)
	}
	return &Manifest{MediaType: DetectMediaType(d.MediaType, raw), Digest: d.Digest, Raw: raw}, nil
}

func (im *importer) fromOCILayout(ctx context.Context) error {
	raw, err := im.a.readSmall("index.json", maxManifestSize)
	if err != nil {
		return err
	}
	var ix Index
	if err := json.Unmarshal(raw, &ix); err != nil {
		return fmt.Errorf("decode index.json: %w", err)
	}
	if len(ix.Manifests) == 0 {
		return errors.New("index.json lists no manifests")
	}
	d, err := selectSource(ix.Manifests, im.o.SourceRef)
	if err != nil {
		return err
	}
	return im.pushTree(ctx, d, im.o.Tag, 0)
}

func selectSource(ds []Descriptor, src string) (Descriptor, error) {
	if src == "" {
		if len(ds) == 1 {
			return ds[0], nil
		}
		var names []string
		for _, d := range ds {
			names = append(names, refName(d))
		}
		return Descriptor{}, fmt.Errorf("archive contains %d images (%s); choose one with source reference", len(ds), strings.Join(names, ", "))
	}
	for _, d := range ds {
		n := refName(d)
		if n == src || d.Digest == src || strings.HasSuffix(n, "/"+src) || strings.HasSuffix(n, ":"+src) {
			return d, nil
		}
	}
	return Descriptor{}, fmt.Errorf("image %q not found in archive", src)
}

func refName(d Descriptor) string {
	if n := d.Annotations["io.containerd.image.name"]; n != "" {
		return n
	}
	if n := d.Annotations["org.opencontainers.image.ref.name"]; n != "" {
		return n
	}
	return d.Digest
}

// pushTree загружает манифест со всеми зависимостями; ref — тег или digest.
func (im *importer) pushTree(ctx context.Context, d Descriptor, ref string, depth int) error {
	if depth > 4 {
		return errors.New("index nesting is too deep")
	}
	m, err := im.manifestBlob(d)
	if err != nil {
		return err
	}
	switch {
	case IsIndex(m.MediaType):
		ix, err := m.ParseIndex()
		if err != nil {
			return err
		}
		var present []Descriptor
		missing := 0
		for _, ch := range ix.Manifests {
			if _, ok := im.a.get(blobPath(ch.Digest)); ok {
				present = append(present, ch)
			} else {
				missing++
			}
		}
		// Явно указанная платформа или неполный индекс (типично для `docker save` из
		// containerd-хранилища) — загружаем один образ под тегом.
		if im.o.Platform != nil || missing > 0 {
			want := im.o.Platform
			sub := &Index{Manifests: present}
			if want == nil {
				var real []Descriptor
				for _, p := range present {
					if p.Platform == nil || p.Platform.OS != "unknown" {
						real = append(real, p)
					}
				}
				if len(real) != 1 {
					return fmt.Errorf("archive has an incomplete multi-platform index (%d manifests missing); specify platform", missing)
				}
				return im.pushTree(ctx, real[0], ref, depth+1)
			}
			ch, err := sub.SelectPlatform(want)
			if err != nil {
				return err
			}
			return im.pushTree(ctx, *ch, ref, depth+1)
		}
		for _, ch := range present {
			if err := im.pushTree(ctx, ch, ch.Digest, depth+1); err != nil {
				return err
			}
		}
	case IsImageManifest(m.MediaType):
		imf, err := m.ParseImage()
		if err != nil {
			return err
		}
		for _, bd := range append([]Descriptor{imf.Config}, imf.Layers...) {
			if bd.MediaType == MediaTypeDockerForeignLayer || bd.MediaType == MediaTypeOCINondistrib {
				if _, ok := im.a.get(blobPath(bd.Digest)); !ok {
					continue // внешние слои могут отсутствовать в архиве
				}
			}
			e, err := im.blob(bd)
			if err != nil {
				return err
			}
			if err := im.pushBlob(ctx, bd.Digest, e); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported manifest media type %q", m.MediaType)
	}
	dg, err := im.c.PutManifest(ctx, im.o.Repository, ref, m.MediaType, m.Raw)
	if err != nil {
		return err
	}
	im.o.Progress(ProgressEvent{Stage: "manifest", Digest: dg, Size: int64(len(m.Raw))})
	if ref == im.o.Tag {
		im.res.Digest, im.res.MediaType = dg, m.MediaType
	}
	return nil
}

// --- docker save (legacy manifest.json) ---------------------------------------

type dockerArchiveEntry struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

func (im *importer) fromDockerArchive(ctx context.Context) error {
	raw, err := im.a.readSmall("manifest.json", maxManifestSize)
	if err != nil {
		return err
	}
	var entries []dockerArchiveEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("decode manifest.json: %w", err)
	}
	if len(entries) == 0 {
		return errors.New("manifest.json lists no images")
	}
	entry, err := selectDockerEntry(entries, im.o.SourceRef)
	if err != nil {
		return err
	}
	cfgRaw, err := im.a.readSmall(filepath.ToSlash(entry.Config), 32<<20)
	if err != nil {
		return err
	}
	var cfg ImageConfig
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		return fmt.Errorf("decode image config: %w", err)
	}
	if len(cfg.RootFS.DiffIDs) != len(entry.Layers) {
		return fmt.Errorf("config lists %d diff_ids but archive has %d layers", len(cfg.RootFS.DiffIDs), len(entry.Layers))
	}
	cfgDigest := DigestBytes("sha256", cfgRaw)
	if err := im.pushBlob(ctx, cfgDigest, io.NewSectionReader(bytes.NewReader(cfgRaw), 0, int64(len(cfgRaw)))); err != nil {
		return err
	}
	manifest := ImageManifest{
		SchemaVersion: 2,
		MediaType:     MediaTypeOCIManifest,
		Config:        Descriptor{MediaType: MediaTypeOCIConfig, Digest: cfgDigest, Size: int64(len(cfgRaw))},
	}
	for i, lp := range entry.Layers {
		e, ok := im.a.get(filepath.ToSlash(lp))
		if !ok {
			return fmt.Errorf("layer %s is missing in archive", lp)
		}
		digest, size, err := DigestReader(io.NewSectionReader(e, 0, e.Size()))
		if err != nil {
			return err
		}
		mt, err := layerMediaType(e)
		if err != nil {
			return err
		}
		if mt == MediaTypeOCILayer && digest != cfg.RootFS.DiffIDs[i] {
			return fmt.Errorf("layer %d: digest %s does not match diff_id %s", i, digest, cfg.RootFS.DiffIDs[i])
		}
		if err := im.pushBlob(ctx, digest, e); err != nil {
			return err
		}
		manifest.Layers = append(manifest.Layers, Descriptor{MediaType: mt, Digest: digest, Size: size})
	}
	mraw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	dg, err := im.c.PutManifest(ctx, im.o.Repository, im.o.Tag, MediaTypeOCIManifest, mraw)
	if err != nil {
		return err
	}
	im.o.Progress(ProgressEvent{Stage: "manifest", Digest: dg, Size: int64(len(mraw))})
	im.res.Digest, im.res.MediaType = dg, MediaTypeOCIManifest
	return nil
}

func selectDockerEntry(entries []dockerArchiveEntry, src string) (dockerArchiveEntry, error) {
	if src == "" {
		if len(entries) == 1 {
			return entries[0], nil
		}
		var names []string
		for _, e := range entries {
			names = append(names, strings.Join(e.RepoTags, "|"))
		}
		return dockerArchiveEntry{}, fmt.Errorf("archive contains %d images (%s); choose one with source reference", len(entries), strings.Join(names, ", "))
	}
	for _, e := range entries {
		for _, t := range e.RepoTags {
			if t == src || strings.HasSuffix(t, "/"+src) || strings.HasSuffix(t, ":"+src) {
				return e, nil
			}
		}
	}
	return dockerArchiveEntry{}, fmt.Errorf("image %q not found in archive", src)
}

// layerMediaType определяет сжатие слоя по сигнатуре.
func layerMediaType(r io.ReaderAt) (string, error) {
	var b [4]byte
	n, err := r.ReadAt(b[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	switch {
	case n >= 2 && b[0] == 0x1f && b[1] == 0x8b:
		return MediaTypeOCILayerGzip, nil
	case n >= 4 && b[0] == 0x28 && b[1] == 0xb5 && b[2] == 0x2f && b[3] == 0xfd:
		return MediaTypeOCILayerZstd, nil
	}
	return MediaTypeOCILayer, nil
}
