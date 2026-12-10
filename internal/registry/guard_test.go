package registry

import (
	"context"
	"net"
	"strings"
	"syscall"
	"testing"
)

func TestCheckURL(t *testing.T) {
	g := NewHostGuard(false, []string{"mirror.corp:5000", "https://explicit.corp"})

	ok := []string{
		"https://ghcr.io/owner/app:1",
		"http://mirror.corp:5000/app",    // из allowlist (порт отбрасывается)
		"https://explicit.corp/base/app", // из allowlist со схемой
	}
	for _, u := range ok {
		if err := g.CheckURL(u); err != nil {
			t.Errorf("CheckURL(%q) = %v, want nil", u, err)
		}
	}

	bad := []string{
		"https://127.0.0.1:5000/app", // loopback
		"http://localhost/app",       // loopback
		"https://10.0.0.5/app",       // приватный RFC1918
		"https://192.168.1.1/app",    // приватный RFC1918
		"https://172.16.0.1/app",     // приватный RFC1918
		"https://169.254.1.1/app",    // link-local
		"https://[::1]/app",          // loopback v6
		"https://[fc00::1]/app",      // ULA
		"ftp://host/app",             // схема
		"https:///app",               // без хоста
		"https://u:p@host/app",       // креды
		"https://host/app?query",     // query
	}
	for _, u := range bad {
		if err := g.CheckURL(u); err == nil {
			t.Errorf("CheckURL(%q) = nil, want error", u)
		}
	}
}

// TestCheckURLPrivateRequiresResolve — публичное имя с приватной A-записью
// отвергается. Вместо внешнего DNS используется локальный резолвер: имя
// «localhost» резолвится в 127.0.0.1 без сети.
func TestCheckURLPrivateRequiresResolve(t *testing.T) {
	g := NewHostGuard(false, nil)
	if err := g.CheckURL("http://localhost:1/app"); err == nil {
		t.Fatal("localhost should be rejected")
	}

	gAllow := NewHostGuard(true, nil)
	if err := gAllow.CheckURL("http://localhost:1/app"); err != nil {
		t.Fatalf("allowPrivate: %v", err)
	}
}

func TestGuardControl(t *testing.T) {
	g := NewHostGuard(false, nil)
	var rc syscall.RawConn
	if err := g.Control("tcp", "127.0.0.1:5000", rc); err == nil {
		t.Error("Control(127.0.0.1) should fail")
	}
	if err := g.Control("tcp", "10.1.2.3:443", rc); err == nil {
		t.Error("Control(10.1.2.3) should fail")
	}
	if err := g.Control("tcp", "8.8.8.8:443", rc); err != nil {
		t.Errorf("Control(8.8.8.8) = %v, want nil", err)
	}
	if err := g.Control("tcp", "[::1]:443", rc); err == nil {
		t.Error("Control([::1]) should fail")
	}
	// allowPrivate пропускает всё.
	gp := NewHostGuard(true, nil)
	if err := gp.Control("tcp", "127.0.0.1:5000", rc); err != nil {
		t.Errorf("allowPrivate Control(127.0.0.1) = %v, want nil", err)
	}
}

func TestGuardControlDial(t *testing.T) {
	// Контроль срабатывает на реальном соединении: слушаем на loopback и
	// проверяем, что диалер с guard'ом не подключится.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("no loopback listen:", err)
	}
	defer ln.Close()
	g := NewHostGuard(false, nil)
	_, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Диалер с Control.
	d := guardedDialer(g)
	_, err = d(context.Background(), "tcp", ln.Addr().String())
	if err == nil {
		t.Fatal("guarded dial to loopback should fail")
	}
	if !strings.Contains(err.Error(), "internal") {
		t.Logf("guard error: %v", err)
	}

	// Хост из allowlist с внутренним адресом подключается свободно (проверка
	// по имени хоста коннекта выполняется до резолвинга и до Control).
	host, _, _ := net.SplitHostPort(ln.Addr().String())
	gAllow := NewHostGuard(false, []string{net.JoinHostPort(host, "1")}) // порт в allowlist не учитывается
	dAllow := guardedDialer(gAllow)
	conn, err := dAllow(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("allowlist dial to loopback should succeed: %v", err)
	}
	conn.Close()
}
