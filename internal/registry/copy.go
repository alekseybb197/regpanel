package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// CopyOptions — параметры копирования образа между реестрами.
type CopyOptions struct {
	// TargetRepo — репозиторий в реестре-приёмнике.
	TargetRepo string
	// TargetTag — тег в реестре-приёмнике.
	TargetTag string
	// Platform — не nil: скопировать одну платформу из multi-platform индекса
	// под TargetTag (вместо всего индекса целиком).
	Platform *Platform
	// TempDir — каталог для спулинга блобов (пусто — temp среды исполнения).
	TempDir string
	// Progress — необязательный обработчик прогресса (как у импорта/экспорта).
	Progress func(ProgressEvent)
}

// CopyResult — итог копирования.
type CopyResult struct {
	Source       string `json:"source"` // источник: имя реестра/repo:ref
	Target       string `json:"target"` // приёмник: имя реестра/repo:tag
	Digest       string `json:"digest"`
	MediaType    string `json:"mediaType"`
	BlobsPushed  int    `json:"blobsPushed"`
	BlobsSkipped int    `json:"blobsSkipped"`
	BytesPushed  int64  `json:"bytesPushed"`
}

// srcRefString форматирует ссылку источника для отчёта: repo@digest или repo:tag.
func srcRefString(repo, ref string) string {
	if isDigestRef(ref) {
		return repo + "@" + ref
	}
	return repo + ":" + ref
}

func isDigestRef(ref string) bool {
	return len(ref) > 0 && (strings.HasPrefix(ref, "sha256:") || strings.HasPrefix(ref, "sha512:"))
}

// CopyImage копирует образ из реестра-источника в реестр-приёмник, сохраняя digest
// бит-в-бит. Источником может служить тег или digest. Если srcRef указывает на
// multi-platform индекс:
//   - без o.Platform — переносится весь индекс со всеми платформами;
//   - с o.Platform — под TargetTag копируется единственная выбранная платформа.
//
// Блобы спуливаются во временный файл (GetBlob отдаёт не seekable поток, а PushBlob
// требует ReaderAt) и пропускаются, если уже есть в приёмнике (HEAD). Внешние слои,
// отсутствующие в источнике (foreign/nondistributable тянутся по urls), пропускаются.
func CopyImage(ctx context.Context, src *Client, srcRepo, srcRef string, dst *Client, o CopyOptions) (*CopyResult, error) {
	if dst.opts.ReadOnly {
		return nil, ErrReadOnly
	}
	if err := ValidateRepository(srcRepo); err != nil {
		return nil, err
	}
	if err := ValidateReference(srcRef); err != nil {
		return nil, err
	}
	if err := ValidateRepository(o.TargetRepo); err != nil {
		return nil, err
	}
	if err := ValidateTag(o.TargetTag); err != nil {
		return nil, err
	}
	if o.Progress == nil {
		o.Progress = func(ProgressEvent) {}
	}
	m, err := src.GetManifest(ctx, srcRepo, srcRef)
	if err != nil {
		return nil, err
	}
	cp := &copier{
		src:     src,
		dst:     dst,
		srcRepo: srcRepo,
		o:       o,
		res: &CopyResult{
			Source: src.Name() + "/" + srcRefString(srcRepo, srcRef),
			Target: dst.Name() + "/" + o.TargetRepo + ":" + o.TargetTag,
		},
	}
	if err := cp.copyTree(ctx, m, o.TargetTag, 0); err != nil {
		return nil, err
	}
	o.Progress(ProgressEvent{Stage: "done", Digest: cp.res.Digest, Size: cp.res.BytesPushed})
	return cp.res, nil
}

type copier struct {
	src     *Client
	dst     *Client
	srcRepo string
	o       CopyOptions
	res     *CopyResult
}

// copyTree переносит манифест со всеми зависимостями; ref — тег или digest в приёмнике.
// Структура зеркалит importer.pushTree, но источник — второй клиент, а не tar-архив.
func (cp *copier) copyTree(ctx context.Context, m *Manifest, ref string, depth int) error {
	if depth > 4 {
		return errors.New("index nesting is too deep")
	}
	switch {
	case IsIndex(m.MediaType):
		ix, err := m.ParseIndex()
		if err != nil {
			return err
		}
		if cp.o.Platform != nil {
			d, err := ix.SelectPlatform(cp.o.Platform)
			if err != nil {
				return err
			}
			chm, err := cp.src.GetManifest(ctx, cp.srcRepo, d.Digest)
			if err != nil {
				return err
			}
			return cp.copyTree(ctx, chm, ref, depth+1)
		}
		for _, ch := range ix.Manifests {
			chm, err := cp.src.GetManifest(ctx, cp.srcRepo, ch.Digest)
			if err != nil {
				return err
			}
			if err := cp.copyTree(ctx, chm, ch.Digest, depth+1); err != nil {
				return err
			}
		}
	case IsImageManifest(m.MediaType):
		im, err := m.ParseImage()
		if err != nil {
			return err
		}
		for _, bd := range append([]Descriptor{im.Config}, im.Layers...) {
			if err := cp.copyBlob(ctx, bd); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported manifest media type %q (only OCI / Docker schema2 images and indexes can be copied)", m.MediaType)
	}
	dg, err := cp.dst.PutManifest(ctx, cp.o.TargetRepo, ref, m.MediaType, m.Raw)
	if err != nil {
		return err
	}
	cp.o.Progress(ProgressEvent{Stage: "manifest", Digest: dg, Size: int64(len(m.Raw))})
	if ref == cp.o.TargetTag {
		cp.res.Digest, cp.res.MediaType = dg, m.MediaType
	}
	return nil
}

// copyBlob переносит один блоб, пропуская уже имеющийся в приёмнике.
func (cp *copier) copyBlob(ctx context.Context, d Descriptor) error {
	if err := ValidateDigest(d.Digest); err != nil {
		return err
	}
	exists, err := cp.dst.BlobExists(ctx, cp.o.TargetRepo, d.Digest)
	if err != nil {
		return err
	}
	if exists {
		cp.res.BlobsSkipped++
		cp.o.Progress(ProgressEvent{Stage: "skip", Digest: d.Digest, Size: d.Size})
		return nil
	}
	rc, size, err := cp.src.GetBlob(ctx, cp.srcRepo, d.Digest)
	if err != nil {
		// Внешний слой может отсутствовать в источнике — его тянет сам потребитель по urls.
		if isForeignLayer(d.MediaType) && StatusCode(err) == 404 {
			cp.res.BlobsSkipped++
			cp.o.Progress(ProgressEvent{Stage: "skip", Digest: d.Digest, Size: d.Size})
			return nil
		}
		return fmt.Errorf("get blob %s: %w", d.Digest, err)
	}
	defer rc.Close()
	if size >= 0 && d.Size > 0 && size != d.Size {
		return fmt.Errorf("blob %s: registry reports size %d, manifest says %d", d.Digest, size, d.Size)
	}
	tmp, err := os.CreateTemp(cp.o.TempDir, "regpanel-copy-*.blob")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
	// io.Copy дочитывает поток до EOF — на EOF VerifyingReader сверяет digest.
	n, err := io.Copy(tmp, rc)
	if err != nil {
		return fmt.Errorf("spool blob %s: %w", d.Digest, err)
	}
	if d.Size > 0 && n != d.Size {
		return fmt.Errorf("blob %s: short blob %d of %d bytes", d.Digest, n, d.Size)
	}
	pushed, err := cp.dst.PushBlob(ctx, cp.o.TargetRepo, d.Digest, io.NewSectionReader(tmp, 0, n))
	if err != nil {
		return fmt.Errorf("push blob %s: %w", d.Digest, err)
	}
	if pushed {
		cp.res.BlobsPushed++
		cp.res.BytesPushed += n
		cp.o.Progress(ProgressEvent{Stage: "blob", Digest: d.Digest, Size: n})
	} else {
		cp.res.BlobsSkipped++
		cp.o.Progress(ProgressEvent{Stage: "skip", Digest: d.Digest, Size: n})
	}
	return nil
}

func isForeignLayer(mt string) bool {
	return mt == MediaTypeDockerForeignLayer || mt == MediaTypeOCINondistrib
}
