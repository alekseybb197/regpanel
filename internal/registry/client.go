package registry

import (
	"bytes"
	"context"
	"crypto"
	_ "crypto/sha256" // регистрация хешей для crypto.Hash
	_ "crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Options — параметры подключения к реестру.
type Options struct {
	Name     string
	URL      string
	Username string
	Password string
	Token    string
	Insecure bool
	CAFile   string
	PullHost string
	Timeout  time.Duration
	PageSize int
	ReadOnly bool
	// UserAgent — значение заголовка User-Agent.
	UserAgent string
	// Transport — подмена транспорта (тесты).
	Transport http.RoundTripper
	// HostGuard — ограничение адресов внешнего источника (защита от SSRF).
	// Проверяется при установке каждого соединения (в т.ч. bearer-realm).
	HostGuard *HostGuard
	// ContainerAPI — провайдерский API каталога, тегов и удаления (напр. Selectel).
	// nil — все операции идут через Docker Registry API v2.
	ContainerAPI *ContainerAPIOptions
}

// Client — клиент одного реестра. Безопасен для конкурентного использования.
type Client struct {
	opts Options
	base *url.URL
	// hc — для коротких запросов (API, манифесты) с общим таймаутом.
	hc *http.Client
	// stream — для блобов: без общего таймаута, только таймауты соединения/заголовков,
	// чтобы большие слои не обрывались.
	stream *http.Client
	auth   *authenticator
	// catalog — провайдерский backend для каталога/тегов/удаления (nil — чистый v2).
	catalog catalogBackend
}

// Максимальный размер манифеста (как в distribution).
const maxManifestSize = 4 << 20

// maxListEntries ограничивает пагинацию каталога и тегов.
const maxListEntries = 1_000_000

// New создаёт клиента.
func New(o Options) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(o.URL, "/"))
	if err != nil {
		return nil, fmt.Errorf("registry %s: %w", o.Name, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("registry %s: unsupported scheme %q", o.Name, u.Scheme)
	}
	if o.Timeout == 0 {
		o.Timeout = 60 * time.Second
	}
	if o.PageSize == 0 {
		o.PageSize = 500
	}
	if o.PullHost == "" {
		o.PullHost = u.Host
	}
	if o.UserAgent == "" {
		o.UserAgent = "regpanel"
	}
	rt := o.Transport
	if rt == nil {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: o.Insecure} //nolint:gosec // осознанная опция для стендов
		if o.CAFile != "" {
			pem, err := os.ReadFile(o.CAFile)
			if err != nil {
				return nil, fmt.Errorf("registry %s: read caFile: %w", o.Name, err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("registry %s: caFile contains no certificates", o.Name)
			}
			tlsCfg.RootCAs = pool
		}
		rt = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           guardedDialer(o.HostGuard),
			TLSClientConfig:       tlsCfg,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: o.Timeout,
			ExpectContinueTimeout: time.Second,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		}
	}
	c := &Client{
		opts:   o,
		base:   u,
		hc:     &http.Client{Transport: rt, Timeout: o.Timeout, CheckRedirect: checkRedirect},
		stream: &http.Client{Transport: rt, CheckRedirect: checkRedirect},
		auth:   newAuthenticator(o.Username, o.Password, o.Token),
	}
	if o.ContainerAPI != nil {
		ca, err := newContainerAPI(*o.ContainerAPI, c.hc, o.UserAgent)
		if err != nil {
			return nil, fmt.Errorf("registry %s: %w", o.Name, err)
		}
		c.catalog = ca
	}
	return c, nil
}

// guardedDialer возвращает функцию DialContext с контролем адресов внешнего
// источника. Control получает уже резолвнутый адрес, поэтому проверка allowlist
// по имени выполняется здесь — до разрешения DNS: исключениям разрешены и
// внутренние адреса.
func guardedDialer(g *HostGuard) func(ctx context.Context, network, address string) (net.Conn, error) {
	base := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if g == nil {
		return base.DialContext
	}
	checked := *base // тот же диалер, но с адресным контролем
	checked.Control = g.Control
	checked.ControlContext = func(_ context.Context, network, address string, c syscall.RawConn) error {
		return g.Control(network, address, c)
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if host, _, err := net.SplitHostPort(address); err == nil && g.AllowsHost(host) {
			return base.DialContext(ctx, network, address)
		}
		return checked.DialContext(ctx, network, address)
	}
}

// checkRedirect ограничивает редиректы и запрещает понижение https → http.
// Заголовок Authorization при редиректе на другой хост net/http удаляет сам.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("refusing redirect from https to http")
	}
	return nil
}

// Name — имя реестра из конфигурации.
func (c *Client) Name() string { return c.opts.Name }

// URL — базовый URL.
func (c *Client) URL() string { return c.base.String() }

// PullHost — хост для pull-команд.
func (c *Client) PullHost() string { return c.opts.PullHost }

// ReadOnly — запрещена ли запись.
func (c *Client) ReadOnly() bool { return c.opts.ReadOnly }

// HasContainerAPI — настроен ли провайдерский Container API для этого реестра.
func (c *Client) HasContainerAPI() bool { return c.catalog != nil }

func (c *Client) endpoint(path string, q url.Values) string {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	u.RawPath = ""
	if q != nil {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// bodyFunc создаёт новый экземпляр тела запроса (нужно для повтора после 401).
type bodyFunc func() io.Reader

// do выполняет запрос с аутентификацией и одной повторной попыткой после 401.
func (c *Client) do(ctx context.Context, hc *http.Client, method, rawURL, scope string, hdr http.Header, body bodyFunc, size int64) (*http.Response, error) {
	build := func() (*http.Request, bool, error) {
		var r io.Reader
		if body != nil {
			r = body()
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, r)
		if err != nil {
			return nil, false, err
		}
		if body != nil && size >= 0 {
			req.ContentLength = size
			if size == 0 {
				req.Body = http.NoBody
			}
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		req.Header.Set("User-Agent", c.opts.UserAgent)
		return req, c.auth.apply(req, scope), nil
	}
	req, authSent, err := build()
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	// Признак отправки учётных данных берётся из того запроса, который получил
	// 401, а не из текущей схемы аутентификатора: параллельный запрос мог уже
	// сменить схему, и тогда повтор без кредов дал бы ложный отказ.
	retry, aerr := c.auth.handleChallenge(ctx, c.hc, resp, scope, authSent)
	if aerr != nil {
		drain(resp)
		return nil, aerr
	}
	if !retry {
		return resp, nil
	}
	drain(resp)
	if req, _, err = build(); err != nil {
		return nil, err
	}
	return hc.Do(req)
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// Ping проверяет доступность API v2 и учётные данные. При настроенном
// Container API проверяется провайдерский путь (см. docs/usage.md).
func (c *Client) Ping(ctx context.Context) error {
	if c.catalog != nil {
		return c.catalog.Ping(ctx)
	}
	resp, err := c.do(ctx, c.hc, http.MethodGet, c.endpoint("/v2/", nil), "", nil, nil, -1)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return readError(resp, "ping")
	}
	return nil
}

// Catalog возвращает список репозиториев (с пагинацией).
func (c *Client) Catalog(ctx context.Context) ([]string, error) {
	if c.catalog != nil {
		return c.catalog.Catalog(ctx)
	}
	var out struct {
		Repositories []string `json:"repositories"`
	}
	var all []string
	err := c.paginate(ctx, "/v2/_catalog", scopeCatalog(), func(b []byte) (int, error) {
		out.Repositories = nil
		if err := json.Unmarshal(b, &out); err != nil {
			return 0, err
		}
		all = append(all, out.Repositories...)
		return len(all), nil
	})
	return all, err
}

// Tags возвращает список тегов репозитория.
func (c *Client) Tags(ctx context.Context, repo string) ([]string, error) {
	if err := ValidateRepository(repo); err != nil {
		return nil, err
	}
	if c.catalog != nil {
		return c.catalog.Tags(ctx, repo)
	}
	var out struct {
		Tags []string `json:"tags"`
	}
	var all []string
	err := c.paginate(ctx, "/v2/"+repo+"/tags/list", scopePull(repo), func(b []byte) (int, error) {
		out.Tags = nil
		if err := json.Unmarshal(b, &out); err != nil {
			return 0, err
		}
		all = append(all, out.Tags...)
		return len(all), nil
	})
	return all, err
}

func (c *Client) paginate(ctx context.Context, path, scope string, page func([]byte) (int, error)) error {
	next := c.endpoint(path, url.Values{"n": {strconv.Itoa(c.opts.PageSize)}})
	for pages := 0; next != ""; pages++ {
		if pages > 10000 {
			return errors.New("too many pages")
		}
		resp, err := c.do(ctx, c.hc, http.MethodGet, next, scope, nil, nil, -1)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			err := readError(resp, "list "+path)
			drain(resp)
			return err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		drain(resp)
		if err != nil {
			return err
		}
		n, err := page(b)
		if err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
		if n > maxListEntries {
			return errors.New("list is too large")
		}
		next, err = c.nextLink(resp.Header.Get("Link"))
		if err != nil {
			return err
		}
	}
	return nil
}

// nextLink разбирает заголовок Link: <url>; rel="next" и проверяет, что ссылка
// указывает на тот же реестр (защита от SSRF через ответ сервера).
func (c *Client) nextLink(h string) (string, error) {
	for _, part := range strings.Split(h, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) && !strings.Contains(part, "rel=next") {
			continue
		}
		start, end := strings.IndexByte(part, '<'), strings.IndexByte(part, '>')
		if start < 0 || end < start {
			return "", fmt.Errorf("malformed Link header %q", h)
		}
		ref, err := url.Parse(part[start+1 : end])
		if err != nil {
			return "", err
		}
		u := c.base.ResolveReference(ref)
		if u.Host != c.base.Host || u.Scheme != c.base.Scheme {
			return "", fmt.Errorf("pagination link points to foreign host %q", u.Host)
		}
		return u.String(), nil
	}
	return "", nil
}

// GetManifest получает манифест по тегу или digest и проверяет его целостность.
func (c *Client) GetManifest(ctx context.Context, repo, ref string) (*Manifest, error) {
	if err := ValidateRepository(repo); err != nil {
		return nil, err
	}
	if err := ValidateReference(ref); err != nil {
		return nil, err
	}
	hdr := http.Header{"Accept": {ManifestAccept}}
	resp, err := c.do(ctx, c.hc, http.MethodGet, c.endpoint("/v2/"+repo+"/manifests/"+ref, nil), scopePull(repo), hdr, nil, -1)
	if err != nil {
		return nil, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp, "get manifest "+repo+":"+ref)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxManifestSize {
		return nil, fmt.Errorf("manifest exceeds %d bytes", maxManifestSize)
	}
	m := &Manifest{MediaType: DetectMediaType(resp.Header.Get("Content-Type"), raw), Raw: raw}
	alg := "sha256"
	if strings.HasPrefix(ref, "sha512:") {
		alg = "sha512"
	}
	m.Digest = DigestBytes(alg, raw)
	if strings.Contains(ref, ":") && m.Digest != ref {
		return nil, fmt.Errorf("manifest digest mismatch: requested %s, got %s", ref, m.Digest)
	}
	// Для schema1 с подписью digest считается иначе — доверяем заголовку.
	if hd := resp.Header.Get("Docker-Content-Digest"); hd != "" && !strings.Contains(ref, ":") {
		if m.MediaType == MediaTypeDockerSchema1Sig {
			m.Digest = hd
		} else if hd != m.Digest && !strings.HasPrefix(hd, "sha512:") {
			return nil, fmt.Errorf("manifest digest mismatch: header %s, content %s", hd, m.Digest)
		}
	}
	return m, nil
}

// HeadManifest возвращает дескриптор манифеста без загрузки тела.
func (c *Client) HeadManifest(ctx context.Context, repo, ref string) (*Descriptor, error) {
	if err := ValidateRepository(repo); err != nil {
		return nil, err
	}
	if err := ValidateReference(ref); err != nil {
		return nil, err
	}
	hdr := http.Header{"Accept": {ManifestAccept}}
	resp, err := c.do(ctx, c.hc, http.MethodHead, c.endpoint("/v2/"+repo+"/manifests/"+ref, nil), scopePull(repo), hdr, nil, -1)
	if err != nil {
		return nil, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp, "head manifest "+repo+":"+ref)
	}
	ct, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return &Descriptor{MediaType: strings.TrimSpace(ct), Digest: resp.Header.Get("Docker-Content-Digest"), Size: resp.ContentLength}, nil
}

// GetBlob открывает поток блоба. Вызывающий обязан закрыть ReadCloser.
// Возвращаемый поток проверяет digest и размер при достижении EOF.
func (c *Client) GetBlob(ctx context.Context, repo, digest string) (io.ReadCloser, int64, error) {
	if err := ValidateRepository(repo); err != nil {
		return nil, 0, err
	}
	if err := ValidateDigest(digest); err != nil {
		return nil, 0, err
	}
	resp, err := c.do(ctx, c.stream, http.MethodGet, c.endpoint("/v2/"+repo+"/blobs/"+digest, nil), scopePull(repo), nil, nil, -1)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		defer drain(resp)
		return nil, 0, readError(resp, "get blob "+digest)
	}
	vr, err := NewVerifyingReader(resp.Body, digest, resp.ContentLength)
	if err != nil {
		drain(resp)
		return nil, 0, err
	}
	return vr, resp.ContentLength, nil
}

// GetBlobBytes читает небольшой блоб (например, конфигурацию) целиком.
func (c *Client) GetBlobBytes(ctx context.Context, repo, digest string, limit int64) ([]byte, error) {
	rc, size, err := c.GetBlob(ctx, repo, digest)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if size > limit {
		return nil, fmt.Errorf("blob %s is too large (%d bytes)", digest, size)
	}
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("blob %s is too large", digest)
	}
	return b, nil
}

// BlobExists проверяет наличие блоба.
func (c *Client) BlobExists(ctx context.Context, repo, digest string) (bool, error) {
	resp, err := c.do(ctx, c.hc, http.MethodHead, c.endpoint("/v2/"+repo+"/blobs/"+digest, nil), scopePush(repo), nil, nil, -1)
	if err != nil {
		return false, err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, readError(resp, "head blob "+digest)
}

// ReaderAtSize — источник блоба, допускающий повторное чтение (для повтора после 401).
type ReaderAtSize interface {
	io.ReaderAt
	Size() int64
}

// PushBlob загружает блоб монолитно (POST + PUT ?digest=). Если блоб уже есть — пропускает.
// Возвращает true, если блоб был загружен.
func (c *Client) PushBlob(ctx context.Context, repo, digest string, src ReaderAtSize) (bool, error) {
	if c.opts.ReadOnly {
		return false, ErrReadOnly
	}
	if err := ValidateRepository(repo); err != nil {
		return false, err
	}
	if err := ValidateDigest(digest); err != nil {
		return false, err
	}
	if ok, err := c.BlobExists(ctx, repo, digest); err != nil {
		return false, err
	} else if ok {
		return false, nil
	}
	resp, err := c.do(ctx, c.hc, http.MethodPost, c.endpoint("/v2/"+repo+"/blobs/uploads/", nil), scopePush(repo), nil, func() io.Reader { return http.NoBody }, 0)
	if err != nil {
		return false, err
	}
	drain(resp)
	if resp.StatusCode != http.StatusAccepted {
		return false, readError(resp, "start upload")
	}
	loc, err := c.uploadLocation(resp)
	if err != nil {
		return false, err
	}
	q := loc.Query()
	q.Set("digest", digest)
	loc.RawQuery = q.Encode()

	body := func() io.Reader { return io.NewSectionReader(src, 0, src.Size()) }
	hdr := http.Header{"Content-Type": {"application/octet-stream"}}
	resp, err = c.do(ctx, c.stream, http.MethodPut, loc.String(), scopePush(repo), hdr, body, src.Size())
	if err != nil {
		return false, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusCreated {
		return false, readError(resp, "finish upload "+digest)
	}
	return true, nil
}

func (c *Client) uploadLocation(resp *http.Response) (*url.URL, error) {
	l := resp.Header.Get("Location")
	if l == "" {
		return nil, errors.New("upload response has no Location header")
	}
	ref, err := url.Parse(l)
	if err != nil {
		return nil, err
	}
	u := c.base.ResolveReference(ref)
	if u.Host != c.base.Host {
		// Некоторые реестры за прокси возвращают внутренний хост; принудительно используем наш.
		u.Scheme, u.Host = c.base.Scheme, c.base.Host
	}
	return u, nil
}

// DeleteManifest удаляет манифест по ссылке (тег или digest). Реестр, как правило,
// удаляет манифест по digest; при удалении по тегу предпочтителен DeleteTag, который
// сначала резолвит тег в digest. Освобождение диска выполняет сборка мусора реестра.
func (c *Client) DeleteManifest(ctx context.Context, repo, ref string) error {
	if c.opts.ReadOnly {
		return ErrReadOnly
	}
	if err := ValidateRepository(repo); err != nil {
		return err
	}
	if err := ValidateReference(ref); err != nil {
		return err
	}
	if c.catalog != nil {
		return c.catalog.DeleteManifest(ctx, repo, ref)
	}
	resp, err := c.do(ctx, c.hc, http.MethodDelete, c.endpoint("/v2/"+repo+"/manifests/"+ref, nil), scopeDelete(repo), nil, nil, -1)
	if err != nil {
		return err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNoContent:
		return nil
	}
	return readError(resp, "delete manifest "+repo+":"+ref)
}

// DeleteTag удаляет тег: резолвит его в digest через HEAD и удаляет манифест по digest.
// Удаление манифеста убирает и все теги, указывавшие на тот же digest.
func (c *Client) DeleteTag(ctx context.Context, repo, tag string) (string, error) {
	if err := ValidateRepository(repo); err != nil {
		return "", err
	}
	if err := ValidateTag(tag); err != nil {
		return "", err
	}
	if c.opts.ReadOnly {
		return "", ErrReadOnly
	}
	if c.catalog != nil {
		// Провайдер удаляет тег напрямую; digest — из последнего списка образов (может быть пуст).
		return c.catalog.DeleteTag(ctx, repo, tag)
	}
	d, err := c.HeadManifest(ctx, repo, tag)
	if err != nil {
		return "", err
	}
	if d.Digest == "" {
		return "", fmt.Errorf("registry did not return Docker-Content-Digest for %s:%s", repo, tag)
	}
	return d.Digest, c.DeleteManifest(ctx, repo, d.Digest)
}

// Cleanup пакетно удаляет ссылки (теги/digest) репозитория через провайдерский
// Container API. Требует настроенного containerAPI.
func (c *Client) Cleanup(ctx context.Context, repo string, refs []string) (CleanupResult, error) {
	if c.opts.ReadOnly {
		return CleanupResult{}, ErrReadOnly
	}
	if err := ValidateRepository(repo); err != nil {
		return CleanupResult{}, err
	}
	if c.catalog == nil {
		return CleanupResult{}, ErrContainerAPIUnsupported
	}
	return c.catalog.Cleanup(ctx, repo, refs)
}

// GarbageCollect запускает сборку мусора реестра через провайдерский Container
// API (асинхронно). Требует настроенного containerAPI.
func (c *Client) GarbageCollect(ctx context.Context, deleteUntagged bool) (GarbageCollectionResult, error) {
	if c.opts.ReadOnly {
		return GarbageCollectionResult{}, ErrReadOnly
	}
	if c.catalog == nil {
		return GarbageCollectionResult{}, ErrContainerAPIUnsupported
	}
	return c.catalog.GarbageCollect(ctx, deleteUntagged)
}

// PutManifest загружает манифест под тегом или digest; возвращает digest.
func (c *Client) PutManifest(ctx context.Context, repo, ref, mediaType string, raw []byte) (string, error) {
	if c.opts.ReadOnly {
		return "", ErrReadOnly
	}
	if err := ValidateRepository(repo); err != nil {
		return "", err
	}
	if err := ValidateReference(ref); err != nil {
		return "", err
	}
	hdr := http.Header{"Content-Type": {mediaType}}
	resp, err := c.do(ctx, c.hc, http.MethodPut, c.endpoint("/v2/"+repo+"/manifests/"+ref, nil), scopePush(repo), hdr, func() io.Reader { return bytes.NewReader(raw) }, int64(len(raw)))
	if err != nil {
		return "", err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusCreated {
		return "", readError(resp, "put manifest "+repo+":"+ref)
	}
	want := DigestBytes("sha256", raw)
	if got := resp.Header.Get("Docker-Content-Digest"); got != "" && got != want && strings.HasPrefix(got, "sha256:") {
		return "", fmt.Errorf("registry reported digest %s, expected %s", got, want)
	}
	return want, nil
}

// --- digest -------------------------------------------------------------------

func hashFor(alg string) (hash.Hash, error) {
	switch alg {
	case "sha256":
		return crypto.SHA256.New(), nil
	case "sha512":
		return crypto.SHA512.New(), nil
	}
	return nil, fmt.Errorf("unsupported digest algorithm %q", alg)
}

// DigestBytes считает digest вида alg:hex.
func DigestBytes(alg string, b []byte) string {
	h, err := hashFor(alg)
	if err != nil {
		panic(err)
	}
	h.Write(b)
	return alg + ":" + hex.EncodeToString(h.Sum(nil))
}

// DigestReader считает sha256 digest и размер потока.
func DigestReader(r io.Reader) (string, int64, error) {
	h := crypto.SHA256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}

// VerifyingReader проверяет digest и размер содержимого при достижении EOF.
type VerifyingReader struct {
	rc     io.ReadCloser
	h      hash.Hash
	want   string
	size   int64
	n      int64
	failed error
}

// NewVerifyingReader оборачивает поток; size < 0 — размер не проверяется.
func NewVerifyingReader(rc io.ReadCloser, digest string, size int64) (*VerifyingReader, error) {
	alg, _, _ := strings.Cut(digest, ":")
	h, err := hashFor(alg)
	if err != nil {
		return nil, err
	}
	return &VerifyingReader{rc: rc, h: h, want: digest, size: size}, nil
}

func (v *VerifyingReader) Read(p []byte) (int, error) {
	if v.failed != nil {
		return 0, v.failed
	}
	n, err := v.rc.Read(p)
	v.h.Write(p[:n])
	v.n += int64(n)
	if v.size >= 0 && v.n > v.size {
		v.failed = fmt.Errorf("blob %s: more data than expected size %d", v.want, v.size)
		return n, v.failed
	}
	if err == io.EOF {
		alg, _, _ := strings.Cut(v.want, ":")
		got := alg + ":" + hex.EncodeToString(v.h.Sum(nil))
		if got != v.want {
			v.failed = fmt.Errorf("blob digest mismatch: expected %s, got %s", v.want, got)
			return n, v.failed
		}
		if v.size >= 0 && v.n != v.size {
			v.failed = fmt.Errorf("blob %s: size mismatch: expected %d, got %d", v.want, v.size, v.n)
			return n, v.failed
		}
	}
	return n, err
}

// Close закрывает исходный поток.
func (v *VerifyingReader) Close() error { return v.rc.Close() }
