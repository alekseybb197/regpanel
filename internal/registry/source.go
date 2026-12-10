package registry

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// ImageSource — источник образа, заданный пользователем: произвольный реестр
// (публичный или приватный) и ссылка образа в нём.
type ImageSource struct {
	// URL — базовый URL API реестра (https://registry-1.docker.io и т.п.).
	URL string
	// Repo и Ref — репозиторий и ссылка (тег или digest) в источнике.
	Repo string
	Ref  string
	// PullHost — хост для docker pull (может отличаться от API-хоста: docker.io).
	PullHost string
	// Name — отображаемое имя источника (хост с портом).
	Name string
}

// Reference возвращает полную ссылку вида repo:tag или repo@digest.
func (s *ImageSource) Reference() string {
	return srcRefString(s.Repo, s.Ref)
}

const (
	dockerPullHost = "docker.io"
	dockerAPIHost  = "registry-1.docker.io"
)

// ParseImageSource разбирает ссылку образа из произвольного реестра. Понятные
// формы (первая компонента с точкой, двоеточием или «localhost» считается хостом):
//
//	nginx:1.25                  → docker.io/library/nginx:1.25
//	bitnami/redis               → docker.io/bitnami/redis:latest
//	ghcr.io/owner/app:1         → https://ghcr.io/owner/app:1
//	registry.corp:5000/app@sha256:… → https://registry.corp:5000/…
//	https://host/repo:tag       → полный URL
//
// Полный URL допускается с путём-префиксом. Креды и query во входе запрещены
// (аналогично валидации реестров конфигурации).
func ParseImageSource(s string) (*ImageSource, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("image source is empty")
	}

	var (
		scheme string
		rest   string
	)
	if i := strings.Index(s, "://"); i > 0 && isASCIIAlpha(s[:i]) {
		scheme = strings.ToLower(s[:i])
		rest = s[i+3:]
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("unsupported scheme %q in image source", scheme)
		}
	} else {
		rest = s
	}

	// Отрезаем путь реестра: хостом считается только первая компонента с точкой,
	// двоеточием (порт) или «localhost» — иначе это короткое имя Docker Hub.
	var host, tail string
	if i := strings.Index(rest, "/"); i >= 0 {
		host, tail = rest[:i], rest[i+1:]
	} else {
		tail = rest
	}
	if !isHostPart(host) {
		host, tail = "", rest
	}
	if host == "" {
		// Короткое имя — Docker Hub.
		host = dockerAPIHost
	} else if err := validateHost(host); err != nil {
		return nil, err
	} else if strings.EqualFold(host, dockerPullHost) {
		host = dockerAPIHost
	}

	// Разбор ссылки из хвоста: repo[:tag|@digest].
	ref, err := ParseReference(tail, "latest")
	if err != nil {
		return nil, err
	}

	if host == dockerAPIHost || host == dockerPullHost {
		// Официальные образы Docker Hub живут в library/<name>.
		if !strings.Contains(ref.Repository, "/") {
			ref.Repository = "library/" + ref.Repository
		}
	}

	base := host
	if scheme == "" {
		scheme = "https"
		if isLocalhostHost(host) {
			scheme = "http"
		}
	}
	return &ImageSource{
		URL:      scheme + "://" + base,
		Repo:     ref.Repository,
		Ref:      ref.Ref(),
		PullHost: pullHostFor(host),
		Name:     host,
	}, nil
}

// pullHostFor возвращает хост для docker pull: для API-хоста Docker Hub — docker.io.
func pullHostFor(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		if h == dockerAPIHost {
			return net.JoinHostPort(dockerPullHost, host[strings.LastIndex(host, ":")+1:])
		}
	}
	if host == dockerAPIHost || host == dockerPullHost {
		return dockerPullHost
	}
	return host
}

// isHostPart — первая компонента ссылки, являющаяся хостом: содержит точку,
// порт (двоеточие) или «localhost».
func isHostPart(host string) bool {
	if host == "" || strings.ContainsAny(host, "@/") {
		return false
	}
	return strings.Contains(host, ".") || strings.Contains(host, ":") || strings.EqualFold(host, "localhost")
}

// validateHost проверяет имя хоста: доменные метки или IP, опционально порт.
func validateHost(host string) error {
	h, port, err := net.SplitHostPort(host)
	if err != nil {
		h, port = host, ""
	}
	h = strings.Trim(h, "[]")
	if h == "" || strings.ContainsAny(h, "@/") {
		return fmt.Errorf("invalid registry host %q", host)
	}
	if net.ParseIP(h) == nil {
		for _, part := range strings.Split(h, ".") {
			if part == "" || len(part) > 63 || !isDNSLabel(part) {
				return fmt.Errorf("invalid registry host %q", host)
			}
		}
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("invalid port in registry host %q", host)
		}
	}
	return nil
}

// isDNSLabel — метка домена: буквы, цифры, дефис.
func isDNSLabel(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return true
}

// isLocalhostHost — loopback-хост (localhost, 127.x, ::1).
func isLocalhostHost(host string) bool {
	h := host
	if hp, _, err := net.SplitHostPort(host); err == nil {
		h = hp
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isASCIIAlpha(s string) bool {
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return len(s) > 0
}
