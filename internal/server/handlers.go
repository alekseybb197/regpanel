package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/alekseybb197/regpanel/internal/registry"
)

//go:embed web
var webFS embed.FS

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	files := http.FileServer(http.FS(static))

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.st.Load() == nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, static, "index.html")
	})
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})))

	mux.HandleFunc("GET /api/info", s.handleInfo)
	mux.HandleFunc("GET /api/registries/{reg}/ping", s.withRegistry(s.handlePing))
	mux.HandleFunc("GET /api/registries/{reg}/repositories", s.withRegistry(s.handleRepositories))
	mux.HandleFunc("GET /api/registries/{reg}/tags", s.withRegistry(s.handleTags))
	mux.HandleFunc("GET /api/registries/{reg}/manifest", s.withRegistry(s.handleManifest))
	mux.HandleFunc("GET /api/registries/{reg}/download/manifest", s.withRegistry(s.handleDownloadManifest))
	mux.HandleFunc("GET /api/registries/{reg}/download/blob", s.withRegistry(s.handleDownloadBlob))
	mux.HandleFunc("GET /api/registries/{reg}/download/image", s.withRegistry(s.handleDownloadImage))
	mux.HandleFunc("POST /api/registries/{reg}/upload", s.withRegistry(s.handleUpload))
	mux.HandleFunc("POST /api/registries/{reg}/copy", func(w http.ResponseWriter, r *http.Request) {
		if err := s.handleCopy(w, r); err != nil {
			status := errorStatus(err)
			if status >= 500 {
				s.log.Warn("registry copy failed", "path", r.URL.Path, "err", err)
			}
			writeError(w, status, err.Error())
		}
	})
	mux.HandleFunc("POST /api/registries/{reg}/pull", func(w http.ResponseWriter, r *http.Request) {
		if err := s.handlePull(w, r); err != nil {
			status := errorStatus(err)
			if status >= 500 {
				s.log.Warn("external image import failed", "path", r.URL.Path, "err", err)
			}
			writeError(w, status, err.Error())
		}
	})
	mux.HandleFunc("DELETE /api/registries/{reg}/tag", s.withRegistry(s.handleDeleteTag))
	mux.HandleFunc("DELETE /api/registries/{reg}/manifest", s.withRegistry(s.handleDeleteManifest))
	mux.HandleFunc("POST /api/registries/{reg}/cleanup", s.withRegistry(s.handleCleanup))
	mux.HandleFunc("POST /api/registries/{reg}/gc", s.withRegistry(s.handleGC))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "unknown API endpoint")
	})

	var panel http.Handler = mux
	panel = withCSRF(panel)
	panel = s.withAuth(panel)

	// MCP-эндпоинт вне цепочки Basic-auth и CSRF: агент не пришлёт
	// X-Regpanel-Request, а аутентификация у него своя (Bearer-токены или
	// Basic панели — внутри обработчика). Security headers и логирование
	// действуют и на него.
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSuffix(r.URL.Path, "/") == "/mcp" { // только сам эндпоинт
			st := s.st.Load()
			if st == nil || st.mcp == nil {
				writeError(w, http.StatusNotFound, "MCP endpoint is disabled (mcp.enabled: true)")
				return
			}
			st.mcp.ServeHTTP(w, r)
			return
		}
		panel.ServeHTTP(w, r)
	})
	var h http.Handler = root
	h = withSecurityHeaders(h)
	h = s.withLogging(h)
	return h
}

// --- общие помощники ----------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// errorStatus переводит ошибку в HTTP-код панели. Ошибки аутентификации реестра
// возвращаются как 502, чтобы браузер не принял их за запрос пароля панели.
func errorStatus(err error) int {
	switch {
	case errors.Is(err, registry.ErrReadOnly):
		return http.StatusForbidden
	case errors.Is(err, registry.ErrContainerAPIUnsupported):
		return http.StatusBadRequest
	case errors.Is(err, registry.ErrGCInProgress):
		return http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case errors.Is(err, errBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, errForbidden):
		return http.StatusForbidden
	}
	switch registry.StatusCode(err) {
	case 0:
		if strings.HasPrefix(err.Error(), "invalid ") || strings.Contains(err.Error(), "not found in") {
			return http.StatusBadRequest
		}
		return http.StatusBadGateway
	case http.StatusNotFound:
		return http.StatusNotFound
	case http.StatusBadRequest:
		return http.StatusBadRequest
	case http.StatusTooManyRequests:
		return http.StatusTooManyRequests
	case http.StatusMethodNotAllowed:
		return http.StatusMethodNotAllowed
	}
	return http.StatusBadGateway
}

// deleteError дополняет отказ реестра (405) подсказкой о настройке удаления.
// Текст — английский: сообщения ошибок API не локализуются (единый источник с CLI).
func deleteError(err error) error {
	if registry.StatusCode(err) == http.StatusMethodNotAllowed {
		return fmt.Errorf("%w (deletion may be disabled in the registry: for registry enable storage.delete.enabled / REGISTRY_STORAGE_DELETE_ENABLED=true; zot allows deletion by default)", err)
	}
	return err
}

var (
	errBadRequest = errors.New("bad request")
	errForbidden  = errors.New("forbidden")
)

func badRequest(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errBadRequest, fmt.Sprintf(format, a...))
}

func forbidden(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errForbidden, fmt.Sprintf(format, a...))
}

type regHandler func(w http.ResponseWriter, r *http.Request, c *registry.Client) error

func (s *Server) withRegistry(h regHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := s.st.Load()
		c, ok := st.registries[r.PathValue("reg")]
		if !ok {
			writeError(w, http.StatusNotFound, "unknown registry")
			return
		}
		if err := h(w, r, c); err != nil {
			status := errorStatus(err)
			if status >= 500 {
				s.log.Warn("registry operation failed", "registry", c.Name(), "path", r.URL.Path, "err", err)
			}
			writeError(w, status, err.Error())
		}
	}
}

func query(r *http.Request, key string, validate func(string) error) (string, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return "", badRequest("parameter %q is required", key)
	}
	if validate != nil {
		if err := validate(v); err != nil {
			return "", badRequest("%v", err)
		}
	}
	return v, nil
}

// safeFilename оставляет в имени файла только безопасные символы.
func safeFilename(parts ...string) string {
	s := strings.Join(parts, "_")
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
			b = append(b, c)
		default:
			b = append(b, '_')
		}
	}
	if len(b) > 180 {
		b = b[:180]
	}
	return strings.Trim(string(b), "._")
}

func attachment(w http.ResponseWriter, name, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, name, url.PathEscape(name)))
	w.Header().Set("Cache-Control", "no-store")
}

func shortDigest(d string) string {
	_, hex, _ := strings.Cut(d, ":")
	if len(hex) > 12 {
		hex = hex[:12]
	}
	return hex
}

// --- обработчики --------------------------------------------------------------

type registryInfo struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	PullHost string `json:"pullHost"`
	ReadOnly bool   `json:"readOnly"`
	// ContainerAPI — настроен ли провайдерский API (cleanup/GC в UI).
	ContainerAPI bool `json:"containerAPI"`
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	st := s.st.Load()
	regs := make([]registryInfo, 0, len(st.order))
	for _, n := range st.registryNames() {
		c := st.registries[n]
		regs = append(regs, registryInfo{Name: n, URL: c.URL(), PullHost: c.PullHost(), ReadOnly: c.ReadOnly(), ContainerAPI: c.HasContainerAPI()})
	}
	user := ""
	if st.auth != nil {
		user, _, _ = r.BasicAuth()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title":          st.cfg.UI.Title,
		"theme":          st.cfg.UI.Theme,
		"language":       st.cfg.UI.Language,
		"version":        s.version,
		"registries":     regs,
		"user":           user,
		"maxUploadSize":  int64(st.cfg.Server.MaxUploadSize),
		"externalImport": st.cfg.Server.ExternalRegistries.IsEnabled(),
	})
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	if err := c.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

func (s *Server) handleRepositories(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	repos, err := c.Catalog(r.Context())
	if err != nil {
		return err
	}
	if repos == nil {
		repos = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"repositories": repos})
	return nil
}

func (s *Server) handleTags(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	tags, err := c.Tags(r.Context(), repo)
	if err != nil {
		return err
	}
	if tags == nil {
		tags = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"repository": repo, "tags": tags})
	return nil
}

type platformView struct {
	Platform     string `json:"platform"`
	Digest       string `json:"digest"`
	MediaType    string `json:"mediaType"`
	Size         int64  `json:"size"`
	ArtifactType string `json:"artifactType,omitempty"`
	Attestation  bool   `json:"attestation,omitempty"`
}

type manifestView struct {
	Registry   string                `json:"registry"`
	Repository string                `json:"repository"`
	Reference  string                `json:"reference"`
	Digest     string                `json:"digest"`
	MediaType  string                `json:"mediaType"`
	Size       int                   `json:"size"`
	Kind       string                `json:"kind"`
	PullRef    string                `json:"pullRef"`
	Manifest   json.RawMessage       `json:"manifest"`
	Platforms  []platformView        `json:"platforms,omitempty"`
	ConfigDesc *registry.Descriptor  `json:"configDescriptor,omitempty"`
	Config     json.RawMessage       `json:"config,omitempty"`
	ConfigErr  string                `json:"configError,omitempty"`
	Layers     []registry.Descriptor `json:"layers,omitempty"`
	TotalSize  int64                 `json:"totalSize"`
}

const maxConfigView = 4 << 20

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	ref, err := query(r, "ref", registry.ValidateReference)
	if err != nil {
		return err
	}
	m, err := c.GetManifest(r.Context(), repo, ref)
	if err != nil {
		return err
	}
	v := manifestView{
		Registry: c.Name(), Repository: repo, Reference: ref, Digest: m.Digest,
		MediaType: m.MediaType, Size: len(m.Raw), Kind: "unknown",
	}
	if json.Valid(m.Raw) {
		v.Manifest = m.Raw
	} else {
		v.Manifest, _ = json.Marshal(string(m.Raw))
	}
	if strings.Contains(ref, ":") {
		v.PullRef = c.PullHost() + "/" + repo + "@" + ref
	} else {
		v.PullRef = c.PullHost() + "/" + repo + ":" + ref
	}
	switch {
	case registry.IsIndex(m.MediaType):
		v.Kind = "index"
		ix, err := m.ParseIndex()
		if err != nil {
			return err
		}
		for _, d := range ix.Manifests {
			pv := platformView{Digest: d.Digest, MediaType: d.MediaType, Size: d.Size, ArtifactType: d.ArtifactType, Platform: d.Platform.String()}
			if d.Platform != nil && d.Platform.OS == "unknown" || d.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
				pv.Attestation = true
			}
			v.Platforms = append(v.Platforms, pv)
		}
	case registry.IsImageManifest(m.MediaType):
		v.Kind = "image"
		im, err := m.ParseImage()
		if err != nil {
			return err
		}
		v.ConfigDesc = &im.Config
		v.Layers = im.Layers
		if v.Layers == nil {
			v.Layers = []registry.Descriptor{}
		}
		for _, l := range im.Layers {
			v.TotalSize += l.Size
		}
		if im.Config.Size <= maxConfigView {
			b, err := c.GetBlobBytes(r.Context(), repo, im.Config.Digest, maxConfigView)
			switch {
			case err != nil:
				v.ConfigErr = err.Error()
			case json.Valid(b):
				v.Config = b
			default:
				v.ConfigErr = "config blob is not JSON (artifact?)"
			}
		} else {
			v.ConfigErr = "config is too large to display"
		}
	case m.MediaType == registry.MediaTypeDockerSchema1 || m.MediaType == registry.MediaTypeDockerSchema1Sig:
		v.Kind = "schema1"
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) handleDownloadManifest(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	ref, err := query(r, "ref", registry.ValidateReference)
	if err != nil {
		return err
	}
	m, err := c.GetManifest(r.Context(), repo, ref)
	if err != nil {
		return err
	}
	name := safeFilename(repo, strings.ReplaceAll(ref, ":", "-")) + ".manifest.json"
	attachment(w, name, "application/json")
	w.Header().Set("Docker-Content-Digest", m.Digest)
	w.Header().Set("X-Manifest-Media-Type", m.MediaType)
	_, _ = w.Write(m.Raw)
	return nil
}

func (s *Server) handleDownloadBlob(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	digest, err := query(r, "digest", registry.ValidateDigest)
	if err != nil {
		return err
	}
	rc, size, err := c.GetBlob(r.Context(), repo, digest)
	if err != nil {
		return err
	}
	defer rc.Close()
	ext := ".bin"
	switch r.URL.Query().Get("kind") {
	case "layer":
		ext = ".tar.gz"
		if mt := r.URL.Query().Get("mediaType"); mt == registry.MediaTypeOCILayer {
			ext = ".tar"
		} else if strings.HasSuffix(mt, "+zstd") {
			ext = ".tar.zst"
		}
	case "config":
		ext = ".json"
	}
	attachment(w, safeFilename(repo, shortDigest(digest))+ext, "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", digest)
	if size >= 0 {
		w.Header().Set("Content-Length", fmt.Sprint(size))
	}
	if _, err := io.Copy(w, rc); err != nil {
		// Заголовки уже отправлены: обрываем соединение, чтобы клиент не получил
		// усечённый или неверный файл как успешный.
		s.log.Error("blob download aborted", "digest", digest, "err", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (s *Server) handleDownloadImage(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	ref, err := query(r, "ref", registry.ValidateReference)
	if err != nil {
		return err
	}
	var plat *registry.Platform
	if p := r.URL.Query().Get("platform"); p != "" {
		if plat, err = registry.ParsePlatform(p); err != nil {
			return badRequest("%v", err)
		}
	}
	// Разрешаем ссылку до отправки заголовков, чтобы ошибки (нет тега, нет платформы)
	// пришли клиенту в виде нормального JSON-ответа.
	ri, err := c.ResolveImage(r.Context(), repo, ref, plat)
	if err != nil {
		return err
	}
	suffix := strings.ReplaceAll(ref, ":", "-")
	if ri.Platform != "" {
		suffix += "_" + strings.ReplaceAll(ri.Platform, "/", "-")
	}
	attachment(w, safeFilename(repo, suffix)+".tar", "application/x-tar")
	var total int64
	im, _ := ri.Manifest.ParseImage()
	for _, l := range im.Layers {
		total += l.Size
	}
	w.Header().Set("X-Image-Digest", ri.Manifest.Digest)
	w.Header().Set("X-Image-Layers-Size", fmt.Sprint(total))
	opts := registry.ExportOptions{}
	if !strings.Contains(ref, ":") {
		opts.RepoTag = c.PullHost() + "/" + repo + ":" + ref
	}
	if _, err := c.ExportImage(r.Context(), repo, ri.Manifest.Digest, &exportWriter{w: w}, opts); err != nil {
		s.log.Error("image export aborted", "repo", repo, "ref", ref, "err", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

// exportWriter скрывает от tar.Writer дополнительные интерфейсы ResponseWriter.
type exportWriter struct{ w io.Writer }

func (e *exportWriter) Write(p []byte) (int, error) { return e.w.Write(p) }

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	if c.ReadOnly() {
		return registry.ErrReadOnly
	}
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	tag, err := query(r, "tag", registry.ValidateTag)
	if err != nil {
		return err
	}
	var plat *registry.Platform
	if p := r.URL.Query().Get("platform"); p != "" {
		if plat, err = registry.ParsePlatform(p); err != nil {
			return badRequest("%v", err)
		}
	}
	cfg := s.st.Load().cfg
	limit := int64(cfg.Server.MaxUploadSize)
	if r.ContentLength > limit {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("archive exceeds maxUploadSize (%d bytes)", limit))
		return nil
	}
	tmp, err := os.CreateTemp(cfg.Server.TempDir, "regpanel-upload-*.tar")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
	body := http.MaxBytesReader(w, r.Body, limit)
	n, err := io.Copy(tmp, body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("archive exceeds maxUploadSize (%d bytes)", limit))
			return nil
		}
		return badRequest("upload interrupted: %v", err)
	}
	if n == 0 {
		return badRequest("empty upload")
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	s.log.Info("importing image", "registry", c.Name(), "repo", repo, "tag", tag, "bytes", n)
	res, err := c.ImportImage(r.Context(), tmp.Name(), registry.ImportOptions{
		Repository: repo, Tag: tag, Platform: plat, SourceRef: r.URL.Query().Get("source"),
		TempDir: cfg.Server.TempDir, MaxUncompressed: 4 * limit,
	})
	if err != nil {
		if registry.StatusCode(err) == 0 {
			return badRequest("%v", err)
		}
		return err
	}
	s.log.Info("image imported", "registry", c.Name(), "ref", res.Reference, "digest", res.Digest, "pushed", res.BlobsPushed, "skipped", res.BlobsSkipped)
	writeJSON(w, http.StatusOK, res)
	return nil
}

// handleCopy копирует образ из реестра-источника ({reg}) в реестр-приёмник (target)
// на стороне панели, без скачивания архива на клиента. Параметры: repo, ref — источник;
// target — имя реестра-приёмника; dstRepo, dstTag — куда положить (по умолчанию те же);
// platform — скопировать одну платформу индекса вместо всего индекса.
func (s *Server) handleCopy(w http.ResponseWriter, r *http.Request) error {
	st := s.st.Load()
	src, ok := st.registries[r.PathValue("reg")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown registry")
		return nil
	}
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	ref, err := query(r, "ref", registry.ValidateReference)
	if err != nil {
		return err
	}
	targetName, err := query(r, "target", nil)
	if err != nil {
		return err
	}
	if targetName == "" {
		return badRequest("target is required")
	}
	dst, ok := st.registries[targetName]
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown target registry %q", targetName))
		return nil
	}
	if dst.ReadOnly() {
		return registry.ErrReadOnly
	}
	dstRepo := r.URL.Query().Get("dstRepo")
	if dstRepo == "" {
		dstRepo = repo
	}
	if err := registry.ValidateRepository(dstRepo); err != nil {
		return badRequest("%v", err)
	}
	dstTag := r.URL.Query().Get("dstTag")
	if dstTag == "" {
		if strings.Contains(ref, ":") {
			return badRequest("dstTag is required when copying by digest")
		}
		dstTag = ref
	}
	if err := registry.ValidateTag(dstTag); err != nil {
		return badRequest("%v", err)
	}
	var plat *registry.Platform
	if p := r.URL.Query().Get("platform"); p != "" {
		if plat, err = registry.ParsePlatform(p); err != nil {
			return badRequest("%v", err)
		}
	}
	cfg := st.cfg
	s.log.Info("copying image", "from", src.Name(), "repo", repo, "ref", ref, "to", dst.Name(), "dstRepo", dstRepo, "dstTag", dstTag)
	return s.streamCopy(w, r, "copy", func(progress func(registry.ProgressEvent)) (*registry.CopyResult, error) {
		return registry.CopyImage(r.Context(), src, repo, ref, dst, registry.CopyOptions{
			TargetRepo: dstRepo, TargetTag: dstTag, Platform: plat, TempDir: cfg.Server.TempDir, Progress: progress,
		})
	})
}

// pullRequest — параметры импорта образа из внешнего реестра. Учётные данные
// передаются в теле (не в query) и нигде не сохраняются.
type pullRequest struct {
	Source   string `json:"source"`
	Username string `json:"username"`
	Password string `json:"password"`
	Token    string `json:"token"`
	Insecure bool   `json:"insecure"`
	Repo     string `json:"repo"`
	Tag      string `json:"tag"`
	Platform string `json:"platform"`
}

// handlePull импортирует образ из произвольного внешнего реестра в реестр {reg}
// панели. Источник задаётся ссылкой (nginx:1.25, ghcr.io/owner/app:1,
// https://host/repo:tag), креды — опционально, разово. Клиент источника
// создаётся на время операции и не сохраняется.
func (s *Server) handlePull(w http.ResponseWriter, r *http.Request) error {
	st := s.st.Load()
	dst, ok := st.registries[r.PathValue("reg")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown registry")
		return nil
	}
	ext := st.cfg.Server.ExternalRegistries
	if !ext.IsEnabled() {
		return forbidden("import from external registries is disabled (server.externalRegistries.enabled)")
	}
	if dst.ReadOnly() {
		return registry.ErrReadOnly
	}
	var req pullRequest
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return badRequest("invalid JSON body: %v", err)
	}
	src, err := registry.ParseImageSource(req.Source)
	if err != nil {
		return badRequest("%v", err)
	}
	if req.Repo == "" {
		return badRequest("repo is required")
	}
	if req.Tag == "" {
		if isDigestRef(src.Ref) {
			return badRequest("tag is required when importing by digest")
		}
		req.Tag = src.Ref
	}
	if err := registry.ValidateRepository(req.Repo); err != nil {
		return badRequest("%v", err)
	}
	if err := registry.ValidateTag(req.Tag); err != nil {
		return badRequest("%v", err)
	}
	var plat *registry.Platform
	if req.Platform != "" {
		if plat, err = registry.ParsePlatform(req.Platform); err != nil {
			return badRequest("%v", err)
		}
	}
	guard := registry.NewHostGuard(ext.AllowPrivate, ext.AllowedHosts)
	if err := guard.CheckURL(src.URL); err != nil {
		return badRequest("%v", err)
	}
	client, err := registry.New(registry.Options{
		URL:       src.URL,
		Name:      src.Name,
		Username:  req.Username,
		Password:  req.Password,
		Token:     req.Token,
		Insecure:  req.Insecure,
		HostGuard: guard,
	})
	if err != nil {
		return badRequest("%v", err)
	}
	cfg := st.cfg
	s.log.Info("pulling image", "from", src.URL, "repo", src.Repo, "ref", src.Ref, "to", dst.Name(), "dstRepo", req.Repo, "dstTag", req.Tag)
	return s.streamCopy(w, r, "pull", func(progress func(registry.ProgressEvent)) (*registry.CopyResult, error) {
		return registry.CopyImage(r.Context(), client, src.Repo, src.Ref, dst, registry.CopyOptions{
			TargetRepo: req.Repo, TargetTag: req.Tag, Platform: plat, TempDir: cfg.Server.TempDir, Progress: progress,
		})
	})
}

func isDigestRef(ref string) bool {
	return strings.HasPrefix(ref, "sha256:") || strings.HasPrefix(ref, "sha512:")
}

// streamProgress — режим отдачи результата копирования/импорта. Клиент просит
// NDJSON-стрим заголовком Accept: application/x-ndjson (использует UI для
// прогресса и отмены); без него операция отвечает одним JSON, как раньше.
func wantsStream(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept") {
		if strings.Contains(v, "application/x-ndjson") {
			return true
		}
	}
	return false
}

// streamCopy выполняет registry.CopyImage через run, при желании клиента стримя
// прогресс событиями (одна JSON-строка на событие, после каждого — Flush):
// {"stage":"manifest|blob|skip",...}, финал {"stage":"done","result":{...}}.
// В потоковом режиме ошибка операции отдаётся событием {"stage":"error",...} при
// HTTP 200 (заголовки уже отправлены); сам текст — как в синхронном ответе.
func (s *Server) streamCopy(w http.ResponseWriter, r *http.Request, what string, run func(progress func(registry.ProgressEvent)) (*registry.CopyResult, error)) error {
	if !wantsStream(r) {
		res, err := run(func(registry.ProgressEvent) {})
		if err != nil {
			if registry.StatusCode(err) == 0 {
				return badRequest("%v", err)
			}
			return err
		}
		s.log.Info(what+" done", "from", res.Source, "to", res.Target, "digest", res.Digest, "pushed", res.BlobsPushed, "skipped", res.BlobsSkipped)
		writeJSON(w, http.StatusOK, res)
		return nil
	}

	events := make(chan registry.ProgressEvent, 32)
	var res *registry.CopyResult
	var runErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, runErr = run(func(ev registry.ProgressEvent) {
			select {
			case events <- ev:
			case <-r.Context().Done():
			}
		})
	}()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	flush := func(v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, werr := w.Write(append(b, '\n')); werr != nil {
			return false
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return true
	}

	flushEvents := func() {
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					return
				}
				if ev.Stage != "done" && !flush(ev) {
					return
				}
			default:
				return
			}
		}
	}
read:
	for {
		select {
		case ev := <-events:
			if ev.Stage != "done" && !flush(ev) {
				break read // клиент оборвал соединение
			}
		case <-r.Context().Done():
			break read
		case <-done:
			break read // операция завершилась — дочитываем буфер ниже
		}
	}
	<-done // отмена контекста прерывает CopyImage; ждём завершения горутины
	flushEvents()

	if runErr != nil {
		status := errorStatus(runErr)
		if status >= 500 {
			s.log.Warn(what+" failed", "path", r.URL.Path, "err", runErr)
		}
		_ = flush(map[string]string{"stage": "error", "error": runErr.Error()})
		return nil
	}
	s.log.Info(what+" done", "from", res.Source, "to", res.Target, "digest", res.Digest, "pushed", res.BlobsPushed, "skipped", res.BlobsSkipped)
	_ = flush(map[string]any{"stage": "done", "result": res})
	return nil
}

// handleDeleteTag удаляет тег: резолвит его в digest и удаляет манифест.
// Освобождение диска выполняет сборка мусора реестра (registry garbage-collect,
// zot gc), а не панель.
func (s *Server) handleDeleteTag(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	if c.ReadOnly() {
		return registry.ErrReadOnly
	}
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	tag, err := query(r, "tag", registry.ValidateTag)
	if err != nil {
		return err
	}
	digest, err := c.DeleteTag(r.Context(), repo, tag)
	if err != nil {
		return deleteError(err)
	}
	s.log.Info("tag deleted", "registry", c.Name(), "repo", repo, "tag", tag, "digest", digest)
	writeJSON(w, http.StatusOK, map[string]any{"repository": repo, "tag": tag, "digest": digest})
	return nil
}

// handleDeleteManifest удаляет манифест по digest (все теги на него исчезнут).
func (s *Server) handleDeleteManifest(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	if c.ReadOnly() {
		return registry.ErrReadOnly
	}
	repo, err := query(r, "repo", registry.ValidateRepository)
	if err != nil {
		return err
	}
	ref, err := query(r, "ref", registry.ValidateReference)
	if err != nil {
		return err
	}
	if err := c.DeleteManifest(r.Context(), repo, ref); err != nil {
		return deleteError(err)
	}
	s.log.Info("manifest deleted", "registry", c.Name(), "repo", repo, "ref", ref)
	writeJSON(w, http.StatusOK, map[string]any{"repository": repo, "reference": ref})
	return nil
}

// handleCleanup пакетно удаляет ссылки (теги/digest) репозитория через
// провайдерский Container API. Тело: {"repo": "...", "references": ["v1", …]}.
func (s *Server) handleCleanup(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	if c.ReadOnly() {
		return registry.ErrReadOnly
	}
	var req struct {
		Repo       string   `json:"repo"`
		References []string `json:"references"`
	}
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return badRequest("invalid JSON body: %v", err)
	}
	if req.Repo == "" {
		return badRequest("repo is required")
	}
	if err := registry.ValidateRepository(req.Repo); err != nil {
		return badRequest("%v", err)
	}
	if len(req.References) == 0 {
		return badRequest("references must not be empty")
	}
	if len(req.References) > 1000 {
		return badRequest("too many references (%d, max 1000)", len(req.References))
	}
	seen := make(map[string]bool, len(req.References))
	refs := make([]string, 0, len(req.References))
	for _, ref := range req.References {
		if err := registry.ValidateReference(ref); err != nil {
			return badRequest("reference %q: %v", ref, err)
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	res, err := c.Cleanup(r.Context(), req.Repo, refs)
	if err != nil {
		return err
	}
	s.log.Info("cleanup done", "registry", c.Name(), "repo", req.Repo, "deleted", len(res.Deleted), "failed", len(res.Failed))
	writeJSON(w, http.StatusOK, map[string]any{"repository": req.Repo, "deleted": res.Deleted, "failed": res.Failed})
	return nil
}

// handleGC запускает сборку мусора реестра через провайдерский Container API
// (асинхронно; 409 — GC уже идёт). Тело: {"deleteUntagged": true} — может отсутствовать.
func (s *Server) handleGC(w http.ResponseWriter, r *http.Request, c *registry.Client) error {
	if c.ReadOnly() {
		return registry.ErrReadOnly
	}
	var req struct {
		DeleteUntagged bool `json:"deleteUntagged"`
	}
	if r.Body != nil && r.Body != http.NoBody {
		body := http.MaxBytesReader(w, r.Body, 4<<10)
		if err := json.NewDecoder(body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			return badRequest("invalid JSON body: %v", err)
		}
	}
	res, err := c.GarbageCollect(r.Context(), req.DeleteUntagged)
	if err != nil {
		return err
	}
	s.log.Info("garbage collection started", "registry", c.Name(), "deleteUntagged", req.DeleteUntagged)
	writeJSON(w, http.StatusOK, map[string]any{"started": res.Started, "deleteUntagged": req.DeleteUntagged})
	return nil
}
