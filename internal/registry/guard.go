package registry

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
)

// HostGuard ограничивает адреса, к которым панель может обращаться как к
// внешнему источнику образов (защита от SSRF). Loopback, приватные и link-local
// адреса запрещены, если они не в AllowedHosts или не разрешены AllowPrivate.
// Проверка выполняется дважды: по URL до запроса (CheckURL) и на моменте
// установки соединения (Control) — последний контроль закрывает DNS-rebinding.
type HostGuard struct {
	// AllowPrivate разрешает loopback, приватные и link-local адреса.
	AllowPrivate bool
	// AllowedHosts — исключения по имени хоста (порт не учитывается).
	AllowedHosts map[string]bool
}

// NewHostGuard строит щит; allowedHosts нормализуются (без схемы и порта).
func NewHostGuard(allowPrivate bool, allowedHosts []string) *HostGuard {
	g := &HostGuard{AllowPrivate: allowPrivate, AllowedHosts: make(map[string]bool, len(allowedHosts))}
	for _, h := range allowedHosts {
		g.AllowedHosts[normalizeAllowedHost(h)] = true
	}
	return g
}

// normalizeAllowedHost — имя хоста в нижнем регистре, без схемы и порта.
func normalizeAllowedHost(h string) string {
	h = strings.TrimSpace(h)
	if i := strings.Index(h, "://"); i > 0 {
		h = h[i+3:]
	}
	h = strings.TrimPrefix(h, "/")
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host // сравнение только по имени хоста, порт не учитывается
	}
	return strings.ToLower(strings.Trim(h, "[]"))
}

// CheckURL проверяет URL источника до выполнения запросов: схема, хост,
// отсутствие кредов/query и адресная политика.
func (g *HostGuard) CheckURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid source URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q in source URL", u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("source URL has no host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("source URL must not contain credentials, query or fragment")
	}
	if g.AllowsHost(u.Host) {
		return nil
	}
	return g.checkHost(u.Hostname())
}

// AllowsHost сообщает, входит ли хост (с портом или без) в исключения allowlist:
// таким хостам разрешены и внутренние адреса — и при проверке URL, и при коннекте.
func (g *HostGuard) AllowsHost(host string) bool {
	if len(g.AllowedHosts) == 0 {
		return false
	}
	return g.AllowedHosts[normalizeAllowedHost(host)]
}

// Control — контроль на моменте соединения (net.Dialer.Control): проверяет уже
// резолвнутый адрес, закрывая DNS-rebinding между CheckURL и коннектом.
func (g *HostGuard) Control(network, address string, _ syscall.RawConn) error {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if err := g.checkIP(ip); err != nil {
			return err
		}
		return nil
	}
	return g.checkHost(host)
}

// checkHost проверяет все IP, на которые разрешается имя хоста.
func (g *HostGuard) checkHost(host string) error {
	if g.AllowPrivate {
		return nil
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return g.checkIP(ip)
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("resolve source host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("source host %q resolves to no addresses", host)
	}
	for _, ip := range ips {
		if err := g.checkIP(ip); err != nil {
			return err
		}
	}
	return nil
}

// checkIP отвергает внутренние адреса (loopback, приватные, link-local, ULA,
// multicast, unspecified) при AllowPrivate=false.
func (g *HostGuard) checkIP(ip net.IP) error {
	if g.AllowPrivate {
		return nil
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return fmt.Errorf("source address %s is internal — allow the host in server.externalRegistries.allowedHosts or set allowPrivate", ip)
	}
	return nil
}
