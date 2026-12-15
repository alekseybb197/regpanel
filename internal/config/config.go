// Package config — модель конфигурации regpanel, загрузка из набора YAML-файлов,
// валидация и отслеживание изменений.
package config

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config — полная конфигурация приложения.
type Config struct {
	Server     Server     `yaml:"server"`
	Registries []Registry `yaml:"registries"`
	Log        Log        `yaml:"log"`
	UI         UI         `yaml:"ui"`
	Watch      Watch      `yaml:"watch"`
	MCP        MCP        `yaml:"mcp"`
}

// MCP — сервер Model Context Protocol: доступ AI-агентов к реестрам.
type MCP struct {
	// Enabled — открыть POST /mcp на запущенном экземпляре панели.
	// Команда `regpanel mcp` (stdio) работает независимо от флага.
	Enabled bool `yaml:"enabled"`
	// ReadOnly — запретить мутирующие инструменты (по умолчанию true).
	ReadOnly *bool `yaml:"readOnly"`
	// Tools — белый список имён инструментов; пусто — все разрешённые.
	Tools []string `yaml:"tools"`
	// Registries — белый список реестров; пусто — все.
	Registries []string `yaml:"registries"`
	// FilesDir — каталог-песочница для инструментов import_image/export_image.
	// Пусто — файловые инструменты недоступны агенту.
	FilesDir string  `yaml:"filesDir"`
	Auth     MCPAuth `yaml:"auth"`
}

// IsReadOnly сообщает, разрешены ли мутации (по умолчанию нет).
func (m MCP) IsReadOnly() bool { return m.ReadOnly == nil || *m.ReadOnly }

// MCPAuth — аутентификация HTTP-агентов.
type MCPAuth struct {
	// Tokens — Bearer-токены агентов. Пусто — наследуется Basic-аутентификация
	// панели (если включена).
	Tokens []MCPToken `yaml:"tokens"`
}

// MCPToken — именованный токен агента. Хранится только PBKDF2-хеш.
type MCPToken struct {
	Name      string `yaml:"name"`
	TokenHash string `yaml:"tokenHash"`
}

// KnownMCPTools — инструменты, которые умеет MCP-сервер. Список живёт здесь,
// чтобы конфигурация могла отвергать опечатки, а пакет mcp использовал его же.
var KnownMCPTools = []string{
	"list_registries",
	"list_repositories",
	"list_tags",
	"inspect_image",
	"get_manifest",
	"copy_image",
	"pull_external",
	"import_image",
	"export_image",
	"delete_tag",
	"delete_manifest",
}

func knownMCPTool(name string) bool {
	for _, t := range KnownMCPTools {
		if t == name {
			return true
		}
	}
	return false
}

// Server — параметры встроенного HTTP(S)-сервера.
type Server struct {
	// Listen — адрес прослушивания. По умолчанию 127.0.0.1:8080 (только localhost).
	Listen            string        `yaml:"listen"`
	TLS               TLS           `yaml:"tls"`
	Auth              Auth          `yaml:"auth"`
	MaxUploadSize     ByteSize      `yaml:"maxUploadSize"`
	TempDir           string        `yaml:"tempDir"`
	ReadHeaderTimeout time.Duration `yaml:"readHeaderTimeout"`
	IdleTimeout       time.Duration `yaml:"idleTimeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdownTimeout"`
	// TrustProxyHeaders — доверять X-Forwarded-For при логировании и лимитах (за reverse proxy).
	TrustProxyHeaders bool `yaml:"trustProxyHeaders"`
	// ExternalRegistries — импорт образов из внешних реестров (команда pull).
	ExternalRegistries ExternalRegistries `yaml:"externalRegistries"`
}

// ExternalRegistries — политика импорта образов из произвольных внешних
// реестров (публичных и приватных). Учётные данные источников вводятся разово
// и не сохраняются.
type ExternalRegistries struct {
	// Enabled разрешает операцию pull (по умолчанию true).
	Enabled *bool `yaml:"enabled"`
	// AllowPrivate разрешает loopback, приватные и link-local адреса источников.
	AllowPrivate bool `yaml:"allowPrivate"`
	// AllowedHosts — исключения: хосты источников вида host[:port], которым
	// разрешены внутренние адреса (порт не учитывается).
	AllowedHosts []string `yaml:"allowedHosts"`
}

// IsEnabled сообщает, разрешён ли импорт из внешних реестров (по умолчанию да).
func (e ExternalRegistries) IsEnabled() bool { return e.Enabled == nil || *e.Enabled }

// TLS — настройки HTTPS. Enabled без certFile/keyFile = самоподписанный сертификат.
type TLS struct {
	Enabled    bool       `yaml:"enabled"`
	CertFile   string     `yaml:"certFile"`
	KeyFile    string     `yaml:"keyFile"`
	SelfSigned SelfSigned `yaml:"selfSigned"`
}

// SelfSigned — параметры автоматически создаваемого сертификата.
type SelfSigned struct {
	// Hosts — DNS-имена и IP для SAN. По умолчанию localhost, 127.0.0.1, ::1 и hostname.
	Hosts []string `yaml:"hosts"`
	// CacheDir — каталог для сохранения сертификата между перезапусками (пусто — только в памяти).
	CacheDir string        `yaml:"cacheDir"`
	ValidFor time.Duration `yaml:"validFor"`
}

// UsesSelfSigned сообщает, нужен ли самоподписанный сертификат.
func (t TLS) UsesSelfSigned() bool { return t.Enabled && t.CertFile == "" && t.KeyFile == "" }

// Auth — аутентификация доступа к панели.
type Auth struct {
	Basic BasicAuth `yaml:"basic"`
}

// BasicAuth — HTTP Basic аутентификация.
type BasicAuth struct {
	Enabled bool   `yaml:"enabled"`
	Realm   string `yaml:"realm"`
	Users   []User `yaml:"users"`
}

// User — учётная запись панели. Задаётся ровно одно из Password, PasswordFile, PasswordHash.
type User struct {
	Username     string `yaml:"username"`
	Password     string `yaml:"password"`
	PasswordFile string `yaml:"passwordFile"`
	// PasswordHash — PBKDF2-SHA256 хеш (см. `regpanel hash-password`).
	PasswordHash string `yaml:"passwordHash"`
}

// Registry — подключение к Docker Registry (Distribution API v2).
type Registry struct {
	Name         string `yaml:"name"`
	URL          string `yaml:"url"`
	Username     string `yaml:"username"`
	Password     string `yaml:"password"`
	PasswordFile string `yaml:"passwordFile"`
	// Token — статический bearer-токен (альтернатива username/password).
	Token     string `yaml:"token"`
	TokenFile string `yaml:"tokenFile"`
	// Insecure — не проверять TLS-сертификат реестра (только для стендов).
	Insecure bool   `yaml:"insecure"`
	CAFile   string `yaml:"caFile"`
	// PullHost — хост:порт для pull-команд и тегов при экспорте (по умолчанию — хост из URL).
	PullHost string        `yaml:"pullHost"`
	Timeout  time.Duration `yaml:"timeout"`
	PageSize int           `yaml:"pageSize"`
	// ReadOnly — запретить загрузку и удаление образов в этом реестре.
	ReadOnly bool `yaml:"readOnly"`
	// ContainerAPI — провайдерский API каталога и удаления (напр. Selectel Container
	// Registry, где /v2/_catalog не реализован). nil — только Docker Registry API v2.
	// Данные (манифесты, блобы, загрузка/выгрузка) по-прежнему идут через v2.
	ContainerAPI *ContainerAPI `yaml:"containerAPI"`
}

// ContainerAPI — подключение к провайдерскому Container Registry API.
type ContainerAPI struct {
	// URL — база API, напр. https://cr.selcloud.ru/api (путь /api включается в URL).
	URL string `yaml:"url"`
	// Registry — имя или id реестра у провайдера.
	Registry string `yaml:"registry"`
	// RepoPrefix — префикс имён репозиториев в пути Docker API (обычно имя реестра:
	// образ cr.selcloud.ru/<registry>/<image> — репозиторий <registry>/<image>).
	// Пусто — имена используются как есть.
	RepoPrefix string `yaml:"repoPrefix"`
	// Token — готовый токен для заголовка X-Auth-Token (альтернатива iam; см. iam —
	// regpanel обновляет его сам по username/password через Identity v3).
	Token     string `yaml:"token"`
	TokenFile string `yaml:"tokenFile"`
	// IAM — динамическое получение токена через OpenStack Identity v3.
	IAM *IAM `yaml:"iam"`
}

// IAM — учётные данные OpenStack для получения IAM-токена.
type IAM struct {
	// AuthURL — адрес выпуска токенов, напр.
	// https://cloud.api.selcloud.ru/identity/v3/auth/tokens.
	AuthURL  string `yaml:"authURL"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// PasswordFile — пароль из файла (альтернатива password).
	PasswordFile string `yaml:"passwordFile"`
	// Domain — имя домена (аккаунта), используется и для пользователя, и для проекта.
	Domain string `yaml:"domain"`
	// Project — имя или id проекта, в scope которого выпускается токен.
	Project string `yaml:"project"`
}

// Log — журналирование.
type Log struct {
	Level  string `yaml:"level"`  // debug|info|warn|error
	Format string `yaml:"format"` // text|json
}

// UI — параметры интерфейса.
type UI struct {
	Title string `yaml:"title"`
	Theme string `yaml:"theme"` // auto|light|dark — тема по умолчанию
	// Language — язык интерфейса панели: en|ru|zh.
	Language string `yaml:"language"`
}

// Watch — отслеживание изменений конфигурации.
type Watch struct {
	Enabled  *bool         `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
}

// IsEnabled — по умолчанию отслеживание включено.
func (w Watch) IsEnabled() bool { return w.Enabled == nil || *w.Enabled }

// ByteSize — размер в байтах; принимает 1024, 512KiB, 10MiB, 2GiB, 1GB.
type ByteSize int64

// UnmarshalYAMLScalar реализует yamlite.ScalarUnmarshaler.
func (b *ByteSize) UnmarshalYAMLScalar(s string) error {
	v, err := ParseByteSize(s)
	if err != nil {
		return err
	}
	*b = v
	return nil
}

var sizeUnits = []struct {
	suffix string
	mult   int64
}{
	{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
	{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1},
}

// ParseByteSize разбирает строку размера.
func ParseByteSize(s string) (ByteSize, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	num := s
	for _, u := range sizeUnits {
		if strings.HasSuffix(s, u.suffix) {
			mult = u.mult
			num = strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q (examples: 512MiB, 10GiB)", s)
	}
	if n > 0 && mult > (1<<62)/n {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return ByteSize(n * mult), nil
}

// Значения по умолчанию.
const (
	DefaultListen        = "127.0.0.1:8080"
	DefaultMaxUpload     = ByteSize(10 << 30)
	DefaultRegistryTO    = 60 * time.Second
	DefaultPageSize      = 500
	DefaultWatchInterval = 2 * time.Second
)

// ApplyDefaults заполняет незаданные поля.
func (c *Config) ApplyDefaults() {
	s := &c.Server
	if s.Listen == "" {
		s.Listen = DefaultListen
	}
	if s.MaxUploadSize == 0 {
		s.MaxUploadSize = DefaultMaxUpload
	}
	if s.ReadHeaderTimeout == 0 {
		s.ReadHeaderTimeout = 10 * time.Second
	}
	if s.IdleTimeout == 0 {
		s.IdleTimeout = 120 * time.Second
	}
	if s.ShutdownTimeout == 0 {
		s.ShutdownTimeout = 15 * time.Second
	}
	if s.Auth.Basic.Realm == "" {
		s.Auth.Basic.Realm = "regpanel"
	}
	if s.TLS.SelfSigned.ValidFor == 0 {
		s.TLS.SelfSigned.ValidFor = 365 * 24 * time.Hour
	}
	for i := range c.Registries {
		r := &c.Registries[i]
		if r.Timeout == 0 {
			r.Timeout = DefaultRegistryTO
		}
		if r.PageSize == 0 {
			r.PageSize = DefaultPageSize
		}
		if r.PullHost == "" {
			if u, err := url.Parse(r.URL); err == nil {
				r.PullHost = u.Host
			}
		}
		if ca := r.ContainerAPI; ca != nil {
			ca.URL = strings.TrimRight(ca.URL, "/")
			ca.Registry = strings.TrimSpace(ca.Registry)
			ca.RepoPrefix = strings.Trim(ca.RepoPrefix, "/")
			if ca.IAM != nil {
				ca.IAM.AuthURL = strings.TrimRight(ca.IAM.AuthURL, "/")
			}
		}
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "text"
	}
	if c.UI.Title == "" {
		c.UI.Title = "regpanel"
	}
	if c.UI.Theme == "" {
		c.UI.Theme = "auto"
	}
	if c.UI.Language == "" {
		c.UI.Language = "en"
	}
	if c.Watch.Interval == 0 {
		c.Watch.Interval = DefaultWatchInterval
	}
}

var registryNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

// Validate проверяет согласованность конфигурации (после ApplyDefaults).
func (c *Config) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }

	if _, port, err := net.SplitHostPort(c.Server.Listen); err != nil {
		add("server.listen: %v", err)
	} else if p, err := strconv.Atoi(port); err != nil || p < 0 || p > 65535 {
		add("server.listen: invalid port %q", port)
	}
	t := c.Server.TLS
	if (t.CertFile == "") != (t.KeyFile == "") {
		add("server.tls: certFile and keyFile must be set together")
	}
	if !t.Enabled && t.CertFile != "" {
		add("server.tls: certFile is set but tls.enabled is false")
	}
	if c.Server.TLS.SelfSigned.ValidFor < time.Hour {
		add("server.tls.selfSigned.validFor: must be at least 1h")
	}
	if c.Server.MaxUploadSize < 0 {
		add("server.maxUploadSize: must be positive")
	}
	ba := c.Server.Auth.Basic
	if ba.Enabled && len(ba.Users) == 0 {
		add("server.auth.basic: enabled but no users defined")
	}
	seenUsers := map[string]bool{}
	for i, u := range ba.Users {
		p := fmt.Sprintf("server.auth.basic.users[%d]", i)
		if u.Username == "" || strings.Contains(u.Username, ":") {
			add("%s.username: must be non-empty and must not contain ':'", p)
		}
		if seenUsers[u.Username] {
			add("%s.username: duplicate %q", p, u.Username)
		}
		seenUsers[u.Username] = true
		n := 0
		for _, s := range []string{u.Password, u.PasswordFile, u.PasswordHash} {
			if s != "" {
				n++
			}
		}
		if n != 1 {
			add("%s: exactly one of password, passwordFile, passwordHash is required", p)
		}
		if u.PasswordHash != "" {
			if _, err := ParsePasswordHash(u.PasswordHash); err != nil {
				add("%s.passwordHash: %v", p, err)
			}
		}
	}
	seen := map[string]bool{}
	for i, r := range c.Registries {
		p := fmt.Sprintf("registries[%d]", i)
		if !registryNameRe.MatchString(r.Name) {
			add("%s.name: %q must match %s", p, r.Name, registryNameRe)
		}
		if seen[r.Name] {
			add("%s.name: duplicate %q", p, r.Name)
		}
		seen[r.Name] = true
		u, err := url.Parse(r.URL)
		switch {
		case err != nil:
			add("%s.url: %v", p, err)
		case u.Scheme != "http" && u.Scheme != "https":
			add("%s.url: scheme must be http or https", p)
		case u.Host == "":
			add("%s.url: host is required", p)
		case u.User != nil:
			add("%s.url: credentials in URL are not allowed, use username/password", p)
		case u.RawQuery != "" || u.Fragment != "":
			add("%s.url: query and fragment are not allowed", p)
		}
		if r.Password != "" && r.PasswordFile != "" {
			add("%s: password and passwordFile are mutually exclusive", p)
		}
		if r.Token != "" && r.TokenFile != "" {
			add("%s: token and tokenFile are mutually exclusive", p)
		}
		if (r.Token != "" || r.TokenFile != "") && r.Username != "" {
			add("%s: token and username/password are mutually exclusive", p)
		}
		if r.Timeout < time.Second {
			add("%s.timeout: must be at least 1s", p)
		}
		if r.PageSize < 1 || r.PageSize > 10000 {
			add("%s.pageSize: must be in 1..10000", p)
		}
		if ca := r.ContainerAPI; ca != nil {
			cp := p + ".containerAPI"
			if ca.URL == "" {
				add("%s.url: is required", cp)
			} else if u, err := url.Parse(ca.URL); err != nil {
				add("%s.url: %v", cp, err)
			} else if u.Scheme != "http" && u.Scheme != "https" {
				add("%s.url: scheme must be http or https", cp)
			} else if u.Host == "" {
				add("%s.url: host is required", cp)
			} else if u.User != nil {
				add("%s.url: credentials in URL are not allowed", cp)
			} else if u.RawQuery != "" || u.Fragment != "" {
				add("%s.url: query and fragment are not allowed", cp)
			}
			if ca.Registry == "" {
				add("%s.registry: is required", cp)
			}
			n := 0
			for _, set := range []bool{ca.IAM != nil, ca.Token != "", ca.TokenFile != ""} {
				if set {
					n++
				}
			}
			switch {
			case n == 0:
				add("%s: one of iam, token, tokenFile is required", cp)
			case n > 1:
				add("%s: iam, token and tokenFile are mutually exclusive", cp)
			}
			if ca.Token != "" && ca.TokenFile != "" {
				add("%s: token and tokenFile are mutually exclusive", cp)
			}
			if iam := ca.IAM; iam != nil {
				ip := cp + ".iam"
				if iam.AuthURL == "" {
					add("%s.authURL: is required", ip)
				} else if u, err := url.Parse(iam.AuthURL); err != nil {
					add("%s.authURL: %v", ip, err)
				} else if u.Scheme != "http" && u.Scheme != "https" {
					add("%s.authURL: scheme must be http or https", ip)
				} else if u.Host == "" {
					add("%s.authURL: host is required", ip)
				}
				if iam.Username == "" {
					add("%s.username: is required", ip)
				}
				if iam.Password == "" && iam.PasswordFile == "" {
					add("%s: one of password, passwordFile is required", ip)
				}
				if iam.Password != "" && iam.PasswordFile != "" {
					add("%s: password and passwordFile are mutually exclusive", ip)
				}
				if iam.Domain == "" {
					add("%s.domain: is required", ip)
				}
				if iam.Project == "" {
					add("%s.project: is required", ip)
				}
			}
		}
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level: must be debug|info|warn|error")
	}
	switch c.Log.Format {
	case "text", "json":
	default:
		add("log.format: must be text|json")
	}
	switch c.UI.Theme {
	case "auto", "light", "dark":
	default:
		add("ui.theme: must be auto|light|dark")
	}
	switch c.UI.Language {
	case "en", "ru", "zh":
	default:
		add("ui.language: must be en|ru|zh")
	}
	seenHosts := map[string]bool{}
	for i, h := range c.Server.ExternalRegistries.AllowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || strings.ContainsAny(h, " /@") {
			add("server.externalRegistries.allowedHosts[%d]: invalid host %q", i, h)
			continue
		}
		if strings.Count(h, ":") > 1 {
			add("server.externalRegistries.allowedHosts[%d]: IPv6 must be in brackets", i, h)
			continue
		}
		if seenHosts[h] {
			add("server.externalRegistries.allowedHosts[%d]: duplicate %q", i, h)
		}
		seenHosts[h] = true
	}
	if c.Watch.Interval < 200*time.Millisecond {
		add("watch.interval: must be at least 200ms")
	}
	errs = append(errs, c.validateMCP(seen)...)
	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// validateMCP проверяет секцию mcp. registries — уже собранные имена реестров.
func (c *Config) validateMCP(registries map[string]bool) []string {
	m := c.MCP
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if m.FilesDir != "" && !filepath.IsAbs(m.FilesDir) {
		add("mcp.filesDir: must be an absolute path")
	}
	seenTools := map[string]bool{}
	for i, t := range m.Tools {
		if !knownMCPTool(t) {
			add("mcp.tools[%d]: unknown tool %q", i, t)
		}
		if seenTools[t] {
			add("mcp.tools[%d]: duplicate %q", i, t)
		}
		seenTools[t] = true
	}
	seenRegs := map[string]bool{}
	for i, r := range m.Registries {
		if r == "" {
			add("mcp.registries[%d]: must be non-empty", i)
			continue
		}
		if !registries[r] {
			add("mcp.registries[%d]: unknown registry %q", i, r)
		}
		if seenRegs[r] {
			add("mcp.registries[%d]: duplicate %q", i, r)
		}
		seenRegs[r] = true
	}
	seenTokens := map[string]bool{}
	for i, t := range m.Auth.Tokens {
		p := fmt.Sprintf("mcp.auth.tokens[%d]", i)
		if t.Name == "" {
			add("%s.name: must be non-empty", p)
		}
		if seenTokens[t.Name] {
			add("%s.name: duplicate %q", p, t.Name)
		}
		seenTokens[t.Name] = true
		if t.TokenHash == "" {
			add("%s.tokenHash: is required", p)
		} else if _, err := ParsePasswordHash(t.TokenHash); err != nil {
			add("%s.tokenHash: %v", p, err)
		}
	}
	return errs
}

// Registry возвращает реестр по имени; пустое имя — первый в списке.
func (c *Config) Registry(name string) (*Registry, bool) {
	if len(c.Registries) == 0 {
		return nil, false
	}
	if name == "" {
		return &c.Registries[0], true
	}
	for i := range c.Registries {
		if c.Registries[i].Name == name {
			return &c.Registries[i], true
		}
	}
	return nil, false
}

// IsLoopback — слушает ли сервер только loopback-интерфейс.
func (s Server) IsLoopback() bool {
	host, _, err := net.SplitHostPort(s.Listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
