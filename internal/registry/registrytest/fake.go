// Package registrytest — in-memory реализация Registry API v2 для тестов:
// каталог и теги с пагинацией, манифесты, блобы, монолитная загрузка,
// аутентификация Basic или Bearer (со встроенным token-сервером).
package registrytest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// AuthMode — режим аутентификации фейкового реестра.
type AuthMode int

const (
	AuthNone AuthMode = iota
	AuthBasic
	AuthBearer
)

// Registry — фейковый реестр.
type Registry struct {
	Server   *httptest.Server
	Mode     AuthMode
	Username string
	Password string

	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string]stored            // digest → manifest
	tags      map[string]map[string]string // repo → tag → digest
	repoBlobs map[string]map[string]bool   // repo → digest
	uploads   map[string]string            // uuid → repo
	tokens    map[string]string            // token → scope
	// DeleteDisabled имитирует реестр с выключенным удалением (registry без
	// REGISTRY_STORAGE_DELETE_ENABLED): DELETE манифеста отвечает 405.
	DeleteDisabled bool
	// Requests — счётчик запросов по методу и пути-шаблону (для проверок в тестах).
	Requests map[string]int
}

type stored struct {
	mediaType string
	raw       []byte
}

// New запускает фейковый реестр.
func New(mode AuthMode) *Registry {
	r := &Registry{
		Mode: mode, Username: "user", Password: "pass",
		blobs: map[string][]byte{}, manifests: map[string]stored{}, tags: map[string]map[string]string{},
		repoBlobs: map[string]map[string]bool{}, uploads: map[string]string{}, tokens: map[string]string{},
		Requests: map[string]int{},
	}
	r.Server = httptest.NewServer(r)
	return r
}

// Close останавливает сервер.
func (r *Registry) Close() { r.Server.Close() }

// URL — адрес реестра.
func (r *Registry) URL() string { return r.Server.URL }

// Host — host:port реестра.
func (r *Registry) Host() string { return strings.TrimPrefix(r.Server.URL, "http://") }

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": msg}}})
}

func (r *Registry) authorized(w http.ResponseWriter, req *http.Request, scope string) bool {
	switch r.Mode {
	case AuthBasic:
		u, p, ok := req.BasicAuth()
		if ok && u == r.Username && p == r.Password {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
	case AuthBearer:
		h := req.Header.Get("Authorization")
		if t, ok := strings.CutPrefix(h, "Bearer "); ok {
			r.mu.Lock()
			granted, exists := r.tokens[t]
			r.mu.Unlock()
			if exists && (scope == "" || scopeCovers(granted, scope)) {
				return true
			}
		}
		ch := fmt.Sprintf(`Bearer realm="%s/token",service="fake-registry"`, r.Server.URL)
		if scope != "" {
			ch += fmt.Sprintf(`,scope="%s"`, scope)
		}
		w.Header().Set("WWW-Authenticate", ch)
	default:
		return true
	}
	writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
	return false
}

// scopeCovers: "repository:x:pull,push" покрывает "repository:x:pull".
func scopeCovers(granted, want string) bool {
	if granted == want {
		return true
	}
	gp := strings.Split(granted, ":")
	wp := strings.Split(want, ":")
	if len(gp) != 3 || len(wp) != 3 || gp[0] != wp[0] || gp[1] != wp[1] {
		return false
	}
	have := map[string]bool{}
	for _, a := range strings.Split(gp[2], ",") {
		have[a] = true
	}
	for _, a := range strings.Split(wp[2], ",") {
		if !have[a] && !have["*"] {
			return false
		}
	}
	return true
}

func (r *Registry) count(key string) {
	r.mu.Lock()
	r.Requests[key]++
	r.mu.Unlock()
}

// ServeHTTP реализует API.
func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	p := req.URL.Path
	switch {
	case p == "/token":
		r.serveToken(w, req)
		return
	case p == "/v2/" || p == "/v2":
		r.count("ping")
		if !r.authorized(w, req, "") {
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	case p == "/v2/_catalog":
		r.count("catalog")
		if !r.authorized(w, req, "registry:catalog:*") {
			return
		}
		r.mu.Lock()
		var repos []string
		for repo, tags := range r.tags {
			if len(tags) > 0 {
				repos = append(repos, repo)
			}
		}
		r.mu.Unlock()
		sort.Strings(repos)
		r.page(w, req, "/v2/_catalog", "repositories", repos)
		return
	}
	rest, ok := strings.CutPrefix(p, "/v2/")
	if !ok {
		http.NotFound(w, req)
		return
	}
	switch {
	case strings.HasSuffix(rest, "/tags/list"):
		repo := strings.TrimSuffix(rest, "/tags/list")
		r.count("tags")
		if !r.authorized(w, req, "repository:"+repo+":pull") {
			return
		}
		r.mu.Lock()
		var tags []string
		for t := range r.tags[repo] {
			tags = append(tags, t)
		}
		r.mu.Unlock()
		if tags == nil {
			writeErr(w, http.StatusNotFound, "NAME_UNKNOWN", "repository name not known to registry")
			return
		}
		sort.Strings(tags)
		r.pageTags(w, req, repo, tags)
	case strings.Contains(rest, "/manifests/"):
		i := strings.LastIndex(rest, "/manifests/")
		r.serveManifest(w, req, rest[:i], rest[i+len("/manifests/"):])
	case strings.Contains(rest, "/blobs/uploads"):
		i := strings.LastIndex(rest, "/blobs/uploads")
		r.serveUpload(w, req, rest[:i], strings.Trim(rest[i+len("/blobs/uploads"):], "/"))
	case strings.Contains(rest, "/blobs/"):
		i := strings.LastIndex(rest, "/blobs/")
		r.serveBlob(w, req, rest[:i], rest[i+len("/blobs/"):])
	default:
		http.NotFound(w, req)
	}
}

func (r *Registry) serveToken(w http.ResponseWriter, req *http.Request) {
	r.count("token")
	u, p, ok := req.BasicAuth()
	if !ok || u != r.Username || p != r.Password {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	if req.URL.Query().Get("service") != "fake-registry" {
		http.Error(w, "bad service", http.StatusBadRequest)
		return
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	r.mu.Lock()
	r.tokens[tok] = req.URL.Query().Get("scope")
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_in": 300})
}

func paginate(req *http.Request, all []string) ([]string, bool) {
	n, _ := strconv.Atoi(req.URL.Query().Get("n"))
	last := req.URL.Query().Get("last")
	start := 0
	if last != "" {
		start = sort.SearchStrings(all, last)
		if start < len(all) && all[start] == last {
			start++
		}
	}
	if n <= 0 || start+n >= len(all) {
		return all[start:], false
	}
	return all[start : start+n], true
}

func (r *Registry) page(w http.ResponseWriter, req *http.Request, path, key string, all []string) {
	items, more := paginate(req, all)
	if more {
		w.Header().Set("Link", fmt.Sprintf(`<%s?n=%s&last=%s>; rel="next"`, path, req.URL.Query().Get("n"), items[len(items)-1]))
	}
	if items == nil {
		items = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{key: items})
}

func (r *Registry) pageTags(w http.ResponseWriter, req *http.Request, repo string, all []string) {
	items, more := paginate(req, all)
	if more {
		w.Header().Set("Link", fmt.Sprintf(`</v2/%s/tags/list?n=%s&last=%s>; rel="next"`, repo, req.URL.Query().Get("n"), items[len(items)-1]))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": items})
}

func (r *Registry) serveManifest(w http.ResponseWriter, req *http.Request, repo, ref string) {
	r.count("manifest:" + req.Method)
	scope := "repository:" + repo + ":pull"
	if req.Method == http.MethodPut {
		scope = "repository:" + repo + ":push"
	} else if req.Method == http.MethodDelete {
		scope = "repository:" + repo + ":pull,delete"
	}
	if !r.authorized(w, req, scope) {
		return
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		r.mu.Lock()
		dg := ref
		if !strings.Contains(ref, ":") {
			dg = r.tags[repo][ref]
		}
		m, ok := r.manifests[dg]
		r.mu.Unlock()
		if !ok {
			writeErr(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
			return
		}
		w.Header().Set("Content-Type", m.mediaType)
		w.Header().Set("Docker-Content-Digest", dg)
		w.Header().Set("Content-Length", strconv.Itoa(len(m.raw)))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = w.Write(m.raw)
		}
	case http.MethodPut:
		raw, _ := io.ReadAll(io.LimitReader(req.Body, 4<<20))
		mt := req.Header.Get("Content-Type")
		if err := r.validateManifest(repo, mt, raw); err != nil {
			writeErr(w, http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", err.Error())
			return
		}
		dg := digestOf(raw)
		if strings.Contains(ref, ":") && ref != dg {
			writeErr(w, http.StatusBadRequest, "DIGEST_INVALID", "digest mismatch")
			return
		}
		r.mu.Lock()
		r.manifests[dg] = stored{mediaType: mt, raw: raw}
		if r.tags[repo] == nil {
			r.tags[repo] = map[string]string{}
		}
		if !strings.Contains(ref, ":") {
			r.tags[repo][ref] = dg
		}
		r.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", dg)
		w.WriteHeader(http.StatusCreated)
	case http.MethodDelete:
		if r.DeleteDisabled {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		r.mu.Lock()
		dg := ref
		if !strings.Contains(ref, ":") {
			dg = r.tags[repo][ref]
		}
		_, ok := r.manifests[dg]
		if ok {
			delete(r.manifests, dg)
			// Удаление манифеста убирает все теги репозитория, указывавшие на него.
			for t, td := range r.tags[repo] {
				if td == dg {
					delete(r.tags[repo], t)
				}
			}
			if len(r.tags[repo]) == 0 {
				delete(r.tags, repo)
			}
		}
		r.mu.Unlock()
		if !ok {
			writeErr(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (r *Registry) validateManifest(repo, mt string, raw []byte) error {
	var m struct {
		Config    *struct{ Digest string }  `json:"config"`
		Layers    []struct{ Digest string } `json:"layers"`
		Manifests []struct{ Digest string } `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.Contains(mt, "index") || strings.Contains(mt, "list") {
		for _, c := range m.Manifests {
			if _, ok := r.manifests[c.Digest]; !ok {
				return fmt.Errorf("manifest %s unknown", c.Digest)
			}
		}
		return nil
	}
	if m.Config == nil {
		return fmt.Errorf("no config")
	}
	for _, d := range append([]struct{ Digest string }{{m.Config.Digest}}, m.Layers...) {
		if !r.repoBlobs[repo][d.Digest] {
			return fmt.Errorf("blob %s unknown to repository", d.Digest)
		}
	}
	return nil
}

func (r *Registry) serveBlob(w http.ResponseWriter, req *http.Request, repo, dg string) {
	r.count("blob:" + req.Method)
	if !r.authorized(w, req, "repository:"+repo+":pull") {
		return
	}
	r.mu.Lock()
	b, ok := r.blobs[dg]
	linked := r.repoBlobs[repo][dg]
	r.mu.Unlock()
	if !ok || !linked {
		writeErr(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}

func (r *Registry) serveUpload(w http.ResponseWriter, req *http.Request, repo, id string) {
	r.count("upload:" + req.Method)
	if !r.authorized(w, req, "repository:"+repo+":push") {
		return
	}
	switch {
	case req.Method == http.MethodPost && id == "":
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		uuid := hex.EncodeToString(b)
		r.mu.Lock()
		r.uploads[uuid] = repo
		r.mu.Unlock()
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+uuid+"?_state=x")
		w.Header().Set("Docker-Upload-UUID", uuid)
		w.WriteHeader(http.StatusAccepted)
	case req.Method == http.MethodPut && id != "":
		r.mu.Lock()
		urepo, ok := r.uploads[id]
		r.mu.Unlock()
		if !ok || urepo != repo || req.URL.Query().Get("_state") != "x" {
			writeErr(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "upload unknown")
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", err.Error())
			return
		}
		dg := req.URL.Query().Get("digest")
		if digestOf(body) != dg {
			writeErr(w, http.StatusBadRequest, "DIGEST_INVALID", "digest mismatch")
			return
		}
		r.storeBlob(repo, body)
		r.mu.Lock()
		delete(r.uploads, id)
		r.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", dg)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (r *Registry) storeBlob(repo string, b []byte) string {
	dg := digestOf(b)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[dg] = b
	if r.repoBlobs[repo] == nil {
		r.repoBlobs[repo] = map[string]bool{}
	}
	r.repoBlobs[repo][dg] = true
	return dg
}

// Image — описание тестового образа.
type Image struct {
	Digest       string
	Manifest     []byte
	Config       []byte
	ConfigDigest string
	Layers       [][]byte
}

// SeedImage помещает в реестр образ с указанным числом случайных (gzip) слоёв.
func (r *Registry) SeedImage(repo, tag, arch string, layers int) Image {
	img := Image{}
	var layerDescs []map[string]any
	var diffIDs []string
	for i := 0; i < layers; i++ {
		raw := randomLayer(fmt.Sprintf("file-%d.txt", i), 1024+i*100)
		gz := gzipBytes(raw)
		img.Layers = append(img.Layers, gz)
		dg := r.storeBlob(repo, gz)
		layerDescs = append(layerDescs, map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": dg, "size": len(gz)})
		diffIDs = append(diffIDs, digestOf(raw))
	}
	cfg, _ := json.Marshal(map[string]any{
		"architecture": arch, "os": "linux", "created": "2026-01-01T00:00:00Z",
		"config": map[string]any{"Cmd": []string{"/bin/sh"}, "Env": []string{"PATH=/bin"}, "Labels": map[string]string{"test": "yes"}},
		"rootfs": map[string]any{"type": "layers", "diff_ids": diffIDs},
	})
	img.Config = cfg
	img.ConfigDigest = r.storeBlob(repo, cfg)
	if layerDescs == nil {
		layerDescs = []map[string]any{}
	}
	man, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": img.ConfigDigest, "size": len(cfg)},
		"layers": layerDescs,
	})
	img.Manifest = man
	img.Digest = r.putManifest(repo, tag, "application/vnd.oci.image.manifest.v1+json", man)
	return img
}

// SeedIndex создаёт multi-arch индекс из образов для указанных архитектур.
func (r *Registry) SeedIndex(repo, tag string, arches ...string) (string, map[string]Image) {
	imgs := map[string]Image{}
	var ms []map[string]any
	for _, a := range arches {
		img := r.SeedImage(repo, "", a, 2)
		imgs[a] = img
		ms = append(ms, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": img.Digest, "size": len(img.Manifest),
			"platform": map[string]string{"os": "linux", "architecture": a},
		})
	}
	ix, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": ms})
	return r.putManifest(repo, tag, "application/vnd.oci.image.index.v1+json", ix), imgs
}

func (r *Registry) putManifest(repo, tag, mt string, raw []byte) string {
	dg := digestOf(raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.manifests[dg] = stored{mediaType: mt, raw: raw}
	if r.tags[repo] == nil {
		r.tags[repo] = map[string]string{}
	}
	if tag != "" {
		r.tags[repo][tag] = dg
	}
	return dg
}

// HasTag сообщает, есть ли тег.
func (r *Registry) HasTag(repo, tag string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.tags[repo][tag]
	return d, ok
}

// Manifest возвращает сырое содержимое манифеста по тегу.
func (r *Registry) Manifest(repo, tag string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.tags[repo][tag]
	if !ok {
		return nil, fmt.Errorf("no manifest for %s:%s", repo, tag)
	}
	return bytes.Clone(r.manifests[d].raw), nil
}

// RepoBlobCount — число блобов, связанных с репозиторием.
func (r *Registry) RepoBlobCount(repo string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.repoBlobs[repo])
}

// Blob возвращает содержимое блоба.
func (r *Registry) Blob(dg string) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Clone(r.blobs[dg])
}
