package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// ContainerAPIOptions — параметры провайдерского Container Registry API
// (Selectel cr.selcloud.ru/api и совместимые). Каталог, теги, ping и удаление
// идут через него; данные (манифесты, блобы) — по-прежнему Docker API v2.
type ContainerAPIOptions struct {
	URL      string // база API, напр. https://cr.selcloud.ru/api
	Registry string // имя или id реестра у провайдера
	// RepoPrefix — префикс имён репозиториев в пути Docker API (обычно имя реестра:
	// образ cr.selcloud.ru/<registry>/<image>). Пусто — имена как есть.
	RepoPrefix string
	Token      string // статический X-Auth-Token (если IAM == nil)
	IAM        *IAMOptions
}

// CleanupResult — итог пакетной очистки репозитория.
type CleanupResult struct {
	Deleted []string         `json:"deleted"`
	Failed  []CleanupFailure `json:"failed"`
}

// CleanupFailure — незакрытая ссылка и причина.
type CleanupFailure struct {
	Reference string `json:"reference"`
	Error     string `json:"error"`
}

// GarbageCollectionResult — запуск сборки мусора (GC асинхронна).
type GarbageCollectionResult struct {
	Started bool `json:"started"`
}

// catalogBackend — операции реестра, которые провайдер выполняет через свой API
// вместо Distribution API v2. Реализован containerAPI; nil в Client — чистый v2.
type catalogBackend interface {
	Ping(context.Context) error
	Catalog(context.Context) ([]string, error)
	Tags(context.Context, string) ([]string, error)
	DeleteManifest(context.Context, string, string) error
	DeleteTag(context.Context, string, string) (string, error)
	Cleanup(context.Context, string, []string) (CleanupResult, error)
	GarbageCollect(context.Context, bool) (GarbageCollectionResult, error)
}

// containerAPI — клиент провайдерского Container Registry API.
// Аутентификация — заголовок X-Auth-Token (IAM-токен): статический из конфига
// либо выпускаемый iamSource с обновлением. При 401 — сброс кеша и один повтор.
type containerAPI struct {
	base      *url.URL // база API (включая путь, напр. /api)
	regRef    string   // имя или id реестра у провайдера
	repoPfx   string   // нормализованный префикс ("name/" или "")
	iam       *iamSource
	staticTok string
	ua        string
	hc        *http.Client

	mu  sync.Mutex
	id  string            // резолв regRef → registry id (кеш)
	exp map[string]string // repo:tag → digest из последнего Tags (для DeleteTag)
}

func newContainerAPI(o ContainerAPIOptions, hc *http.Client, ua string) (*containerAPI, error) {
	u, err := url.Parse(strings.TrimRight(o.URL, "/"))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("containerAPI url: unsupported scheme %q", u.Scheme)
	}
	c := &containerAPI{
		base:   u,
		regRef: strings.TrimSpace(o.Registry),
		ua:     ua,
		hc:     hc,
		exp:    map[string]string{},
	}
	if p := strings.Trim(o.RepoPrefix, "/"); p != "" {
		c.repoPfx = p + "/"
	}
	if o.IAM != nil {
		c.iam = newIAMSource(*o.IAM, hc, ua)
	} else {
		if o.Token == "" {
			return nil, fmt.Errorf("containerAPI: token or iam is required")
		}
		c.staticTok = o.Token
	}
	return c, nil
}

// apiPath строит URL провайдерского эндпоинта. segments — уже готовые к вставке
// сегменты пути (литералы эндпоинта и id реестра); имя репозитория сюда не входит —
// его добавляет repoPath с кодированием слэша как %2F. q кодируется отдельно,
// чтобы закодированные сегменты не попали в query.
func (c *containerAPI) apiPath(segments []string, q url.Values) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(c.base.String(), "/"))
	for _, s := range segments {
		b.WriteByte('/')
		b.WriteString(url.PathEscape(s))
	}
	if q != nil {
		b.WriteByte('?')
		b.WriteString(q.Encode())
	}
	return b.String()
}

// repoPath добавляет к пути репозитория кодированное имя. Имя репозитория —
// единый path-параметр {name} у провайдера: слэш внутри имени обязан быть
// закодирован как %2F, иначе маршрут разобьётся на лишние сегменты и вернёт 404
// (например, charts/xkdp-hb). url.PathEscape кодирует '/' как %2F; Go сохраняет
// исходное кодирование в RawPath, поэтому %2F доходит до сервера как есть.
func repoPath(base, name string) string {
	return strings.TrimRight(base, "/") + "/" + url.PathEscape(strings.Trim(name, "/"))
}

func (c *containerAPI) token(ctx context.Context) (string, error) {
	if c.iam == nil {
		return c.staticTok, nil
	}
	return c.iam.Token(ctx)
}

// request выполняет запрос к Container API с X-Auth-Token. На 401 — один повтор
// после invalidate (для статического токена повтор бессмысленен — ошибка сразу).
func (c *containerAPI) request(ctx context.Context, method, rawURL string, payload any) ([]byte, error) {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			return nil, err
		}
	}
	send := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.ua != "" {
			req.Header.Set("User-Agent", c.ua)
		}
		req.Header.Set("X-Auth-Token", tok)
		return c.hc.Do(req)
	}
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := send(tok)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && c.iam != nil {
		drain(resp)
		c.iam.Invalidate()
		if tok, err = c.token(ctx); err != nil {
			return nil, err
		}
		if resp, err = send(tok); err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, readError(resp, strings.ToLower(method)+" "+rawURL)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

// Ping проверяет доступность Container API и учётные данные (резолв реестра).
func (c *containerAPI) Ping(ctx context.Context) error {
	_, err := c.resolveRegistryID(ctx)
	return err
}

// resolveRegistryID находит id реестра по имени (или принимает id как есть).
// Результат кешируется; сбрасывается при 404 реестра.
func (c *containerAPI) resolveRegistryID(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.id != "" {
		id := c.id
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()

	raw, err := c.request(ctx, http.MethodGet, c.apiPath([]string{"v2", "registries"}, nil), nil)
	if err != nil {
		return "", fmt.Errorf("container api registries: %w", err)
	}
	entries, err := parseObjectList(raw, "registries")
	if err != nil {
		return "", fmt.Errorf("container api registries: %w", err)
	}
	for _, e := range entries {
		id := firstString(e, "id", "registryId", "registry_id", "uuid")
		name := firstString(e, "name", "registry")
		if id == "" {
			continue
		}
		if id == c.regRef || (name != "" && name == c.regRef) {
			c.mu.Lock()
			c.id = id
			c.mu.Unlock()
			return id, nil
		}
	}
	return "", fmt.Errorf("container api: registry %q not found in project", c.regRef)
}

// Catalog — имена репозиториев реестра с префиксом Docker-пути (если задан).
func (c *containerAPI) Catalog(ctx context.Context) ([]string, error) {
	id, err := c.resolveRegistryID(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{"short": {"true"}}
	raw, err := c.request(ctx, http.MethodGet, c.apiPath([]string{"v2", "registries", id, "repositories"}, q), nil)
	if err != nil {
		return nil, fmt.Errorf("container api repositories: %w", err)
	}
	names, err := parseNameList(raw, "repositories", "items")
	if err != nil {
		return nil, fmt.Errorf("container api repositories: %w", err)
	}
	for i, n := range names {
		names[i] = c.repoPfx + n
	}
	return names, nil
}

// Tags — теги репозитория; заодно кеширует digest каждого тега (для DeleteTag).
// Сначала пробуется список образов (v2 …/images): для образов это быстрее и даёт
// digest. Если образов нет (404, пустой список или только чарты) — берутся теги
// репозитория (v1 …/tags), которые есть у любого типа репозитория, включая Helm.
func (c *containerAPI) Tags(ctx context.Context, repo string) ([]string, error) {
	id, err := c.resolveRegistryID(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimPrefix(repo, c.repoPfx)
	base := c.apiPath([]string{"v2", "registries", id, "repositories"}, nil)
	raw, err := c.request(ctx, http.MethodGet, repoPath(base, name)+"/images", nil)
	var entries []map[string]any
	if err == nil {
		entries, err = parseObjectList(raw, "images", "items")
		if err != nil {
			return nil, fmt.Errorf("container api images: %w", err)
		}
	} else if StatusCode(err) != http.StatusNotFound {
		return nil, fmt.Errorf("container api images: %w", err)
	}
	var tags []string
	digests := make(map[string]string, len(entries))
	for _, e := range entries {
		tag := firstString(e, "tag", "name")
		if tag == "" {
			continue
		}
		tags = append(tags, tag)
		if d := firstString(e, "digest"); d != "" {
			digests[repo+":"+tag] = d
		}
	}
	if len(tags) == 0 {
		tags, err = c.tagsV1(ctx, id, name)
		if err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	for k, v := range digests {
		c.exp[k] = v
	}
	c.mu.Unlock()
	return tags, nil
}

// tagsV1 — список тегов репозитория через v1 (единственный метод для Helm-чартов).
// Ошибку (включая 404) отдаём наружу: она отличает пустой репозиторий от неверного
// имени/префикса, который иначе маскировался бы пустым списком.
func (c *containerAPI) tagsV1(ctx context.Context, id, name string) ([]string, error) {
	base := c.apiPath([]string{"v1", "registries", id, "repositories"}, nil)
	raw, err := c.request(ctx, http.MethodGet, repoPath(base, name)+"/tags", nil)
	if err != nil {
		return nil, fmt.Errorf("container api tags: %w", err)
	}
	tags, err := parseNameList(raw, "tags", "items")
	if err != nil {
		return nil, fmt.Errorf("container api tags: %w", err)
	}
	return tags, nil
}

// DeleteManifest удаляет образ по ссылке (тег или digest). Ссылка — отдельный
// path-параметр, поэтому тоже кодируется; имя репозитория со слэшем — через repoPath.
func (c *containerAPI) DeleteManifest(ctx context.Context, repo, ref string) error {
	id, err := c.resolveRegistryID(ctx)
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(repo, c.repoPfx)
	base := c.apiPath([]string{"v1", "registries", id, "repositories"}, nil)
	_, err = c.request(ctx, http.MethodDelete, repoPath(base, name)+"/"+url.PathEscape(ref), nil)
	if err != nil {
		return fmt.Errorf("container api delete: %w", err)
	}
	c.mu.Lock()
	delete(c.exp, repo+":"+ref)
	c.mu.Unlock()
	return nil
}

// DeleteTag удаляет тег напрямую (HEAD-резолв не нужен) и возвращает его digest,
// если он был известен из последнего списка образов.
func (c *containerAPI) DeleteTag(ctx context.Context, repo, tag string) (string, error) {
	c.mu.Lock()
	d := c.exp[repo+":"+tag]
	c.mu.Unlock()
	return d, c.DeleteManifest(ctx, repo, tag)
}

// cleanupRequest — тело batch-очистки. Имя поля уточняется живым прогоном
// (документация не приводит схему); совместимо с {"references":[...]}.
type cleanupRequest struct {
	References []string `json:"references"`
}

// Cleanup пакетно удаляет ссылки репозитория.
func (c *containerAPI) Cleanup(ctx context.Context, repo string, refs []string) (CleanupResult, error) {
	var res CleanupResult
	id, err := c.resolveRegistryID(ctx)
	if err != nil {
		return res, err
	}
	name := strings.TrimPrefix(repo, c.repoPfx)
	raw, err := c.request(ctx, http.MethodPost, c.apiPath([]string{"v1", "registries", id, "repositories", name, "cleanup"}, nil), cleanupRequest{References: refs})
	if err != nil {
		return res, fmt.Errorf("container api cleanup: %w", err)
	}
	// {deleted: [...], failed: [{reference, error} | string]}
	var out struct {
		Deleted json.RawMessage `json:"deleted"`
		Failed  json.RawMessage `json:"failed"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return res, fmt.Errorf("container api cleanup: decode: %w", err)
		}
	}
	res.Deleted = append(res.Deleted, parseNameList0(out.Deleted, "deleted")...)
	res.Failed = append(res.Failed, parseFailures(out.Failed)...)
	c.mu.Lock()
	for _, r := range refs {
		delete(c.exp, repo+":"+r)
	}
	c.mu.Unlock()
	return res, nil
}

// GarbageCollect запускает сборку мусора реестра (асинхронно; 409 — уже идёт).
func (c *containerAPI) GarbageCollect(ctx context.Context, deleteUntagged bool) (GarbageCollectionResult, error) {
	id, err := c.resolveRegistryID(ctx)
	if err != nil {
		return GarbageCollectionResult{}, err
	}
	q := url.Values{"delete-untagged": {fmt.Sprintf("%t", deleteUntagged)}}
	raw, err := c.request(ctx, http.MethodPost, c.apiPath([]string{"v1", "registries", id, "garbage-collection"}, q), nil)
	if err != nil {
		var re *Error
		if errors.As(err, &re) && re.StatusCode == http.StatusConflict {
			return GarbageCollectionResult{}, ErrGCInProgress
		}
		return GarbageCollectionResult{}, fmt.Errorf("container api garbage-collection: %w", err)
	}
	_ = raw
	return GarbageCollectionResult{Started: true}, nil
}

// --- мягкий разбор ответов -----------------------------------------------------

// parseObjectList принимает либо {"<key>": [ {…}, … ]}, либо верхнеуровневый
// массив объектов, либо {"items": [...]} (первый найденный ключ).
func parseObjectList(raw []byte, keys ...string) ([]map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	// верхнеуровневый массив
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			var entries []map[string]any
			// {"repositories": {"items": [...]}} — тоже допускается
			if err := json.Unmarshal(v, &entries); err == nil {
				return entries, nil
			}
			var wrap struct {
				Items []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(v, &wrap); err == nil && wrap.Items != nil {
				return wrap.Items, nil
			}
			return nil, fmt.Errorf("unexpected shape of %q", k)
		}
	}
	return nil, fmt.Errorf("no %s in response", strings.Join(keys, "/"))
}

// parseNameList — список имён: [ "a", "b" ], {"<key>": ["a", …]} или
// [ {"name": "a"}, … ] по первому найденному ключу.
func parseNameList(raw []byte, keys ...string) ([]string, error) {
	var strs []string
	if json.Unmarshal(raw, &strs) == nil {
		return strs, nil
	}
	// {"repositories": ["a", "b"]} — массив строк под ключом
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		for _, k := range keys {
			if v, ok := obj[k]; ok && json.Unmarshal(v, &strs) == nil {
				return strs, nil
			}
		}
	}
	entries, err := parseObjectList(raw, keys...)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if n := firstString(e, "name", "tag", "reference"); n != "" {
			out = append(out, n)
		}
	}
	return out, nil
}

// parseNameList0 — то же, но молча на пустом/битом вводе (для cleanup.deleted).
func parseNameList0(raw json.RawMessage, key string) []string {
	if len(raw) == 0 {
		return nil
	}
	var strs []string
	if json.Unmarshal(raw, &strs) == nil {
		return strs
	}
	var objs []map[string]any
	if json.Unmarshal(raw, &objs) == nil {
		var out []string
		for _, o := range objs {
			if n := firstString(o, "reference", "name", key); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}

func parseFailures(raw json.RawMessage) []CleanupFailure {
	if len(raw) == 0 {
		return nil
	}
	var strs []string
	if json.Unmarshal(raw, &strs) == nil {
		out := make([]CleanupFailure, 0, len(strs))
		for _, s := range strs {
			out = append(out, CleanupFailure{Reference: s})
		}
		return out
	}
	var objs []map[string]any
	if json.Unmarshal(raw, &objs) != nil {
		return nil
	}
	out := make([]CleanupFailure, 0, len(objs))
	for _, o := range objs {
		f := CleanupFailure{
			Reference: firstString(o, "reference", "name", "tag"),
			Error:     firstString(o, "error", "message", "reason"),
		}
		out = append(out, f)
	}
	return out
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

var _ catalogBackend = (*containerAPI)(nil)
