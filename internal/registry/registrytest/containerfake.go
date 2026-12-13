// containerfake.go — in-memory фейк провайдерского Container Registry API
// (каталог, теги, удаление, cleanup, GC) и OpenStack Identity v3 для тестов.
package registrytest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
)

// CTag — образ в фейковом Container API.
type CTag struct {
	Tag    string
	Digest string
}

// Container — фейк Container API + Identity v3 на одном сервере.
// Аутентификация — заголовок X-Auth-Token, выпускаемый POST-ом на /identity/v3/auth/tokens.
type Container struct {
	Server *httptest.Server

	// Token — действующий X-Auth-Token; Identity выдаёт именно его.
	Token string
	// RegistryName/RegistryID — реестр, резолвимый по имени или id.
	RegistryName string
	RegistryID   string

	mu sync.Mutex
	// repos — короткое имя репозитория → образы.
	repos  map[string][]CTag
	seeded bool
	// Issues — число выпусков IAM-токена.
	Issues int
	// FailNext — следующий запрос к Container API отвечает 401 (проверка invalidate).
	FailNext bool
	// GCConflict — garbage-collection отвечает 409 (уже идёт).
	GCConflict bool
	// GCCalls — запросы GC: значения delete-untagged.
	GCCalls []string
	// CleanupFails — ссылки, которые cleanup помечает как failed.
	CleanupFails map[string]bool
	// DeleteCalls — записи "repo/ref" удалённых образов.
	DeleteCalls []string
	// ChartRepos — репозитории, у которых нет образов (Helm-чарты): …/images
	// отвечает 404, а теги отдаются только через v1 …/tags.
	ChartRepos map[string][]string
	// RawPaths — RequestURI запросов к …/repositories (для проверки %2F).
	RawPaths []string
}

// NewContainer запускает фейк с одним реестром "test-registry" (id "reg-1").
func NewContainer() *Container {
	c := &Container{
		Token:        "iam-token",
		RegistryName: "test-registry",
		RegistryID:   "reg-1",
		repos:        map[string][]CTag{},
		CleanupFails: map[string]bool{},
		ChartRepos:   map[string][]string{},
	}
	c.Server = httptest.NewServer(c)
	return c
}

func (c *Container) Close() { c.Server.Close() }
func (c *Container) URL() string {
	return c.Server.URL + "/api"
}

// IdentityURL — адрес выпуска токенов (IAMOptions.AuthURL для тестов).
func (c *Container) IdentityURL() string { return c.Server.URL + "/identity/v3/auth/tokens" }

// Paths — снимок RequestURI запросов к …/repositories.
func (c *Container) Paths() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.RawPaths...)
}

// Seed заполняет репозитории (короткие имена, без префикса).
func (c *Container) Seed(repos map[string][]CTag) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repos = map[string][]CTag{}
	for n, ts := range repos {
		c.repos[n] = append([]CTag(nil), ts...)
	}
	c.seeded = true
}

// Repos — копия текущего состояния (для проверок после удаления).
func (c *Container) Repos() map[string][]CTag {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string][]CTag{}
	for n, ts := range c.repos {
		out[n] = append([]CTag(nil), ts...)
	}
	return out
}

func (c *Container) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/identity/v3/auth/tokens" && r.Method == http.MethodPost:
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		auth, _ := body["auth"].(map[string]any)
		ident, _ := auth["identity"].(map[string]any)
		pw, _ := ident["password"].(map[string]any)
		user, _ := pw["user"].(map[string]any)
		if name, _ := user["name"].(string); name != "api-user" {
			http.Error(w, `{"error":{"message":"invalid credentials"}}`, http.StatusUnauthorized)
			return
		}
		c.mu.Lock()
		c.Issues++
		tok := c.Token
		c.mu.Unlock()
		w.Header().Set("X-Subject-Token", tok)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": map[string]any{"expires_at": "2999-01-01T00:00:00Z"}})
		return
	case strings.HasPrefix(p, "/api/"):
		c.serveAPI(w, r, strings.TrimPrefix(p, "/api"))
	default:
		http.NotFound(w, r)
	}
}

func (c *Container) serveAPI(w http.ResponseWriter, r *http.Request, p string) {
	c.mu.Lock()
	if c.FailNext {
		c.FailNext = false
		c.mu.Unlock()
		http.Error(w, `{"errors":[{"code":"UNAUTHORIZED","message":"token expired"}]}`, http.StatusUnauthorized)
		return
	}
	tok := c.Token
	bad := r.Header.Get("X-Auth-Token") != tok
	if !bad && strings.Contains(r.RequestURI, "/repositories") {
		c.RawPaths = append(c.RawPaths, r.RequestURI)
	}
	c.mu.Unlock()
	if bad {
		http.Error(w, `{"errors":[{"code":"UNAUTHORIZED","message":"bad token"}]}`, http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case p == "/v2/registries" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"registries": []map[string]any{
			{"id": c.RegistryID, "name": c.RegistryName},
			{"id": "other", "name": "another-registry"},
		}})
	case strings.HasPrefix(p, "/v2/registries/"+c.RegistryID+"/repositories"):
		name, op := repoNameOp(p, "/v2/registries/"+c.RegistryID+"/repositories")
		switch {
		case name == "" && op == "" && r.Method == http.MethodGet:
			c.mu.Lock()
			names := make([]string, 0, len(c.repos)+len(c.ChartRepos))
			for n := range c.repos {
				names = append(names, n)
			}
			for n := range c.ChartRepos {
				names = append(names, n)
			}
			sort.Strings(names) // стабильный порядок, как у провайдера
			c.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"repositories": names})
		case op == "images" && r.Method == http.MethodGet:
			c.mu.Lock()
			imgs, ok := c.repos[name]
			chart := !ok
			if !chart {
				_, chart = c.ChartRepos[name]
			}
			c.mu.Unlock()
			if chart {
				// чарты в списке образов не участвуют — только теги v1
				http.NotFound(w, r)
				return
			}
			out := make([]map[string]any, 0, len(imgs))
			for _, t := range imgs {
				out = append(out, map[string]any{"tag": t.Tag, "digest": t.Digest})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"images": out})
		default:
			http.NotFound(w, r)
		}
	case strings.HasPrefix(p, "/v1/registries/"+c.RegistryID+"/repositories/"):
		name, op := repoNameOp(p, "/v1/registries/"+c.RegistryID+"/repositories")
		switch {
		case op == "tags" && r.Method == http.MethodGet:
			c.mu.Lock()
			tags := c.ChartRepos[name]
			c.mu.Unlock()
			if tags == nil {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tags": tags})
		case op == "cleanup" && r.Method == http.MethodPost:
			c.cleanup(w, r, name)
		case op == "" && r.Method == http.MethodDelete:
			// DELETE …/repositories/{name}/{ref}: последний сегмент — ссылка
			i := strings.LastIndexByte(name, '/')
			if i < 0 {
				http.NotFound(w, r)
				return
			}
			c.delete(w, name[:i], name[i+1:])
		default:
			http.NotFound(w, r)
		}
	case p == "/v1/registries/"+c.RegistryID+"/garbage-collection" && r.Method == http.MethodPost:
		c.mu.Lock()
		if c.GCConflict {
			c.mu.Unlock()
			http.Error(w, `{"errors":[{"code":"CONFLICT","message":"gc in progress"}]}`, http.StatusConflict)
			return
		}
		c.GCCalls = append(c.GCCalls, r.URL.Query().Get("delete-untagged"))
		c.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"started": true})
	default:
		http.NotFound(w, r)
	}
}

// repoNameOp разбивает путь после …/repositories на имя репозитория (может
// содержать слэши) и операцию ("images", "tags", "cleanup"), если она есть.
func repoNameOp(p, prefix string) (name, op string) {
	rest := strings.TrimPrefix(p, prefix+"/")
	if rest == "" || rest == p {
		return "", ""
	}
	for _, o := range []string{"images", "tags", "cleanup"} {
		if strings.HasSuffix(rest, "/"+o) {
			return strings.TrimSuffix(rest, "/"+o), o
		}
	}
	return rest, ""
}

func (c *Container) delete(w http.ResponseWriter, name, ref string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tags, ok := c.ChartRepos[name]; ok {
		idx := -1
		for i, t := range tags {
			if t == ref {
				idx = i
				break
			}
		}
		if idx < 0 {
			http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		c.ChartRepos[name] = append(tags[:idx], tags[idx+1:]...)
		c.DeleteCalls = append(c.DeleteCalls, name+"/"+ref)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	imgs, ok := c.repos[name]
	if !ok {
		http.Error(w, `{"errors":[{"code":"NAME_UNKNOWN"}]}`, http.StatusNotFound)
		return
	}
	idx := -1
	for i, t := range imgs {
		if t.Tag == ref || t.Digest == ref {
			idx = i
			break
		}
	}
	if idx < 0 {
		http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
		return
	}
	c.repos[name] = append(imgs[:idx], imgs[idx+1:]...)
	c.DeleteCalls = append(c.DeleteCalls, name+"/"+ref)
	w.WriteHeader(http.StatusNoContent)
}

func (c *Container) cleanup(w http.ResponseWriter, r *http.Request, name string) {
	var req struct {
		References []string `json:"references"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	type failure struct {
		Reference string `json:"reference"`
		Error     string `json:"error"`
	}
	var deleted []string
	var failed []failure
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ref := range req.References {
		if c.CleanupFails[ref] {
			failed = append(failed, failure{Reference: ref, Error: "in use"})
			continue
		}
		imgs := c.repos[name]
		idx := -1
		for i, t := range imgs {
			if t.Tag == ref || t.Digest == ref {
				idx = i
				break
			}
		}
		if idx < 0 {
			failed = append(failed, failure{Reference: ref, Error: fmt.Sprintf("%s not found", ref)})
			continue
		}
		c.repos[name] = append(imgs[:idx], imgs[idx+1:]...)
		deleted = append(deleted, ref)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"deleted": deleted, "failed": failed})
}
