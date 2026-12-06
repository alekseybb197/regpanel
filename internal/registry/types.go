// Package registry — клиент Docker Registry HTTP API v2 (OCI Distribution Spec):
// каталог, теги, манифесты, блобы, аутентификация (Basic/Bearer), экспорт и импорт образов.
package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
)

// Типы медиа манифестов и слоёв.
const (
	MediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeDockerSchema1      = "application/vnd.docker.distribution.manifest.v1+json"
	MediaTypeDockerSchema1Sig   = "application/vnd.docker.distribution.manifest.v1+prettyjws"
	MediaTypeDockerConfig       = "application/vnd.docker.container.image.v1+json"
	MediaTypeDockerLayerGzip    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	MediaTypeDockerForeignLayer = "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip"

	MediaTypeOCIManifest   = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeOCIIndex      = "application/vnd.oci.image.index.v1+json"
	MediaTypeOCIConfig     = "application/vnd.oci.image.config.v1+json"
	MediaTypeOCILayer      = "application/vnd.oci.image.layer.v1.tar"
	MediaTypeOCILayerGzip  = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaTypeOCILayerZstd  = "application/vnd.oci.image.layer.v1.tar+zstd"
	MediaTypeOCINondistrib = "application/vnd.oci.image.layer.nondistributable.v1.tar+gzip"
)

// ManifestAccept — заголовок Accept для получения манифестов любых поддерживаемых видов.
var ManifestAccept = strings.Join([]string{
	MediaTypeOCIIndex, MediaTypeOCIManifest, MediaTypeDockerManifestList, MediaTypeDockerManifest,
	MediaTypeDockerSchema1Sig, MediaTypeDockerSchema1,
}, ", ")

// IsIndex — является ли тип медиа списком манифестов.
func IsIndex(mt string) bool { return mt == MediaTypeOCIIndex || mt == MediaTypeDockerManifestList }

// IsImageManifest — является ли тип медиа манифестом образа.
func IsImageManifest(mt string) bool {
	return mt == MediaTypeOCIManifest || mt == MediaTypeDockerManifest
}

// Platform — платформа образа в индексе.
type Platform struct {
	Architecture string   `json:"architecture"`
	OS           string   `json:"os"`
	OSVersion    string   `json:"os.version,omitempty"`
	OSFeatures   []string `json:"os.features,omitempty"`
	Variant      string   `json:"variant,omitempty"`
}

func (p *Platform) String() string {
	if p == nil {
		return ""
	}
	s := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

// ParsePlatform разбирает "os/arch[/variant]".
func ParsePlatform(s string) (*Platform, error) {
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("invalid platform %q, expected os/arch[/variant]", s)
	}
	p := &Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		p.Variant = parts[2]
	}
	return p, nil
}

// DefaultPlatform — linux/<архитектура хоста>.
func DefaultPlatform() *Platform {
	p := &Platform{OS: "linux", Architecture: runtime.GOARCH}
	if runtime.GOARCH == "arm64" {
		p.Variant = "v8"
	}
	return p
}

// Matches сравнивает платформы; пустой variant в шаблоне совпадает с любым.
func (p *Platform) Matches(want *Platform) bool {
	if p == nil || want == nil {
		return false
	}
	if p.OS != want.OS || p.Architecture != want.Architecture {
		return false
	}
	if want.Variant == "" || p.Variant == want.Variant {
		return true
	}
	// arm64 без variant эквивалентен v8
	return p.Architecture == "arm64" && (p.Variant == "" || p.Variant == "v8") && want.Variant == "v8"
}

// Descriptor — ссылка на контент (OCI descriptor).
type Descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	URLs         []string          `json:"urls,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	Platform     *Platform         `json:"platform,omitempty"`
	ArtifactType string            `json:"artifactType,omitempty"`
}

// ImageManifest — манифест образа (OCI или Docker schema2).
type ImageManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Subject       *Descriptor       `json:"subject,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// Index — индекс / manifest list.
type Index struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Manifests     []Descriptor      `json:"manifests"`
	Subject       *Descriptor       `json:"subject,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// ImageConfig — значимая часть конфигурации образа.
type ImageConfig struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
	Created      string `json:"created,omitempty"`
	Author       string `json:"author,omitempty"`
	Config       struct {
		User         string            `json:"User,omitempty"`
		Env          []string          `json:"Env,omitempty"`
		Entrypoint   []string          `json:"Entrypoint,omitempty"`
		Cmd          []string          `json:"Cmd,omitempty"`
		WorkingDir   string            `json:"WorkingDir,omitempty"`
		Labels       map[string]string `json:"Labels,omitempty"`
		ExposedPorts map[string]any    `json:"ExposedPorts,omitempty"`
	} `json:"config"`
	RootFS struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
	History []struct {
		Created    string `json:"created,omitempty"`
		CreatedBy  string `json:"created_by,omitempty"`
		EmptyLayer bool   `json:"empty_layer,omitempty"`
		Comment    string `json:"comment,omitempty"`
	} `json:"history,omitempty"`
}

// Manifest — сырой манифест с метаданными.
type Manifest struct {
	MediaType string
	Digest    string
	Raw       []byte
}

// probe — общая часть для определения вида манифеста.
type probe struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Manifests     json.RawMessage `json:"manifests"`
	Config        json.RawMessage `json:"config"`
}

// DetectMediaType уточняет тип медиа по содержимому, если сервер вернул общий тип.
func DetectMediaType(contentType string, raw []byte) string {
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.TrimSpace(ct)
	switch ct {
	case MediaTypeOCIIndex, MediaTypeOCIManifest, MediaTypeDockerManifestList, MediaTypeDockerManifest,
		MediaTypeDockerSchema1, MediaTypeDockerSchema1Sig:
		return ct
	}
	var p probe
	if json.Unmarshal(raw, &p) != nil {
		return ct
	}
	if p.MediaType != "" {
		return p.MediaType
	}
	switch {
	case p.SchemaVersion == 1:
		return MediaTypeDockerSchema1Sig
	case p.Manifests != nil:
		return MediaTypeOCIIndex
	case p.Config != nil:
		return MediaTypeOCIManifest
	}
	return ct
}

// ParseImage разбирает манифест образа.
func (m *Manifest) ParseImage() (*ImageManifest, error) {
	if !IsImageManifest(m.MediaType) {
		return nil, fmt.Errorf("%s is not an image manifest", m.MediaType)
	}
	var im ImageManifest
	if err := json.Unmarshal(m.Raw, &im); err != nil {
		return nil, fmt.Errorf("decode image manifest: %w", err)
	}
	for _, d := range append([]Descriptor{im.Config}, im.Layers...) {
		if err := ValidateDigest(d.Digest); err != nil {
			return nil, err
		}
		if d.Size < 0 {
			return nil, fmt.Errorf("negative size in descriptor %s", d.Digest)
		}
	}
	return &im, nil
}

// ParseIndex разбирает индекс.
func (m *Manifest) ParseIndex() (*Index, error) {
	if !IsIndex(m.MediaType) {
		return nil, fmt.Errorf("%s is not an index", m.MediaType)
	}
	var ix Index
	if err := json.Unmarshal(m.Raw, &ix); err != nil {
		return nil, fmt.Errorf("decode index: %w", err)
	}
	for _, d := range ix.Manifests {
		if err := ValidateDigest(d.Digest); err != nil {
			return nil, err
		}
	}
	return &ix, nil
}

// SelectPlatform выбирает манифест из индекса для платформы (атестации buildkit
// с платформой unknown/unknown пропускаются).
func (ix *Index) SelectPlatform(want *Platform) (*Descriptor, error) {
	var avail []string
	for i := range ix.Manifests {
		d := &ix.Manifests[i]
		if d.Platform == nil || d.Platform.OS == "unknown" {
			continue
		}
		avail = append(avail, d.Platform.String())
		if d.Platform.Matches(want) {
			return d, nil
		}
	}
	return nil, fmt.Errorf("platform %s not found in index (available: %s)", want, strings.Join(avail, ", "))
}

var (
	// Грамматика имени репозитория из OCI Distribution Spec.
	repoRe   = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRe    = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$|^sha512:[a-f0-9]{128}$`)
)

// ValidateRepository проверяет имя репозитория.
func ValidateRepository(s string) error {
	if len(s) > 255 || !repoRe.MatchString(s) {
		return fmt.Errorf("invalid repository name %q", s)
	}
	return nil
}

// ValidateTag проверяет тег.
func ValidateTag(s string) error {
	if !tagRe.MatchString(s) {
		return fmt.Errorf("invalid tag %q", s)
	}
	return nil
}

// ValidateDigest проверяет digest (поддерживаются sha256 и sha512).
func ValidateDigest(s string) error {
	if !digestRe.MatchString(s) {
		return fmt.Errorf("invalid digest %q", s)
	}
	return nil
}

// ValidateReference проверяет тег или digest.
func ValidateReference(s string) error {
	if strings.Contains(s, ":") {
		return ValidateDigest(s)
	}
	return ValidateTag(s)
}

// Reference — репозиторий и ссылка (тег или digest).
type Reference struct {
	Repository string
	Tag        string
	Digest     string
}

// Ref возвращает digest, если задан, иначе тег.
func (r Reference) Ref() string {
	if r.Digest != "" {
		return r.Digest
	}
	return r.Tag
}

func (r Reference) String() string {
	s := r.Repository
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// ErrNoTag — ссылка без тега и digest.
var ErrNoTag = errors.New("reference has no tag or digest")

// ParseReference разбирает "repo", "repo:tag", "repo@sha256:...", "repo:tag@sha256:...".
// Без тега и digest подставляется defaultTag (если он непустой).
func ParseReference(s, defaultTag string) (Reference, error) {
	var r Reference
	name := s
	if i := strings.IndexByte(s, '@'); i >= 0 {
		name, r.Digest = s[:i], s[i+1:]
		if err := ValidateDigest(r.Digest); err != nil {
			return r, err
		}
	}
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name, r.Tag = name[:i], name[i+1:]
		if err := ValidateTag(r.Tag); err != nil {
			return r, err
		}
	}
	r.Repository = name
	if err := ValidateRepository(name); err != nil {
		return r, err
	}
	if r.Tag == "" && r.Digest == "" {
		if defaultTag == "" {
			return r, ErrNoTag
		}
		r.Tag = defaultTag
	}
	return r, nil
}
