// Package server — HTTP(S)-сервер веб-панели: API, статика UI, аутентификация,
// TLS и горячее применение конфигурации.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/mcp"
	"github.com/alekseybb197/regpanel/internal/registry"
)

// state — неизменяемый снимок рабочей конфигурации; подменяется атомарно.
type state struct {
	cfg        *config.Config
	registries map[string]*registry.Client
	order      []string
	auth       *basicAuth       // nil — аутентификация выключена
	mcp        *mcp.HTTPHandler // nil — MCP-эндпоинт выключен
}

// Server — веб-панель.
type Server struct {
	log     *slog.Logger
	level   *slog.LevelVar
	version string

	st      atomic.Pointer[state]
	cert    atomic.Pointer[tls.Certificate]
	limiter *failLimiter
	handler http.Handler

	mu        sync.Mutex // управление листенером
	srv       *http.Server
	listenKey string
	addr      net.Addr
	serveErr  chan error
}

// Options — зависимости сервера.
type Options struct {
	Logger  *slog.Logger
	Level   *slog.LevelVar
	Version string
}

// New создаёт сервер из загруженной конфигурации.
func New(l *config.Loaded, o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Level == nil {
		o.Level = new(slog.LevelVar)
	}
	s := &Server{log: o.Logger, level: o.Level, version: o.Version, limiter: newFailLimiter(10, time.Minute)}
	st, err := s.buildState(l.Config)
	if err != nil {
		return nil, err
	}
	if err := s.reloadCert(l.Config); err != nil {
		return nil, err
	}
	s.st.Store(st)
	s.applyLogLevel(l.Config)
	s.handler = s.routes()
	return s, nil
}

// BuildRegistries создаёт клиентов реестров по конфигурации (используется и CLI).
func BuildRegistries(cfg *config.Config, userAgent string) (map[string]*registry.Client, []string, error) {
	m := make(map[string]*registry.Client, len(cfg.Registries))
	order := make([]string, 0, len(cfg.Registries))
	for _, r := range cfg.Registries {
		o := registry.Options{
			Name: r.Name, URL: r.URL, Username: r.Username, Password: r.Password, Token: r.Token,
			Insecure: r.Insecure, CAFile: r.CAFile, PullHost: r.PullHost, Timeout: r.Timeout,
			PageSize: r.PageSize, ReadOnly: r.ReadOnly, UserAgent: userAgent,
		}
		if ca := r.ContainerAPI; ca != nil {
			o.ContainerAPI = &registry.ContainerAPIOptions{
				URL: ca.URL, Registry: ca.Registry, RepoPrefix: ca.RepoPrefix, Token: ca.Token,
			}
			if iam := ca.IAM; iam != nil {
				o.ContainerAPI.IAM = &registry.IAMOptions{
					AuthURL: iam.AuthURL, Username: iam.Username, Password: iam.Password,
					Domain: iam.Domain, Project: iam.Project,
				}
			}
		}
		c, err := registry.New(o)
		if err != nil {
			return nil, nil, err
		}
		m[r.Name] = c
		order = append(order, r.Name)
	}
	return m, order, nil
}

func (s *Server) buildState(cfg *config.Config) (*state, error) {
	regs, order, err := BuildRegistries(cfg, "regpanel/"+s.version)
	if err != nil {
		return nil, err
	}
	st := &state{cfg: cfg, registries: regs, order: order}
	if cfg.Server.Auth.Basic.Enabled {
		if st.auth, err = newBasicAuth(cfg.Server.Auth.Basic); err != nil {
			return nil, err
		}
	}
	if cfg.MCP.Enabled {
		if st.mcp, err = s.buildMCP(st); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// buildMCP создаёт HTTP-обработчик MCP с провайдером, читающим актуальный
// снимок сервера (горячая перезагрузка без пересоздания обработчика).
func (s *Server) buildMCP(st *state) (*mcp.HTTPHandler, error) {
	app := &mcp.App{
		Version: s.version,
		Logger:  s.log,
		Provider: func() mcp.Snapshot {
			cur := s.st.Load()
			if cur == nil {
				cur = st
			}
			return mcp.Snapshot{Config: cur.cfg, Registries: cur.registries, Order: cur.order}
		},
	}
	srv := &mcp.Server{App: app}
	var basic func(string, string) bool
	if st.auth != nil {
		basic = st.auth.verify
	}
	h, err := mcp.NewHTTPHandler(srv, st.cfg.MCP, s.log, basic, st.cfg.Server.IsLoopback())
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	if h.AllowAnonymous {
		s.log.Warn("MCP endpoint is enabled without authentication on loopback; configure mcp.auth.tokens for shared use")
	}
	return h, nil
}

func (s *Server) applyLogLevel(cfg *config.Config) {
	var lv slog.Level
	_ = lv.UnmarshalText([]byte(cfg.Log.Level))
	s.level.Set(lv)
}

func (s *Server) reloadCert(cfg *config.Config) error {
	if !cfg.Server.TLS.Enabled {
		return nil
	}
	cert, fp, err := loadCertificate(cfg.Server.TLS)
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	s.cert.Store(cert)
	s.log.Info("tls certificate loaded", "selfSigned", cfg.Server.TLS.UsesSelfSigned(), "sha256", fp)
	return nil
}

func listenKey(cfg *config.Config) string {
	return fmt.Sprintf("%s|tls=%v", cfg.Server.Listen, cfg.Server.TLS.Enabled)
}

// Handler — корневой HTTP-обработчик (для тестов).
func (s *Server) Handler() http.Handler { return s.handler }

// Addr — фактический адрес листенера (после Start).
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Start открывает листенер в фоне.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startLocked(s.st.Load().cfg)
}

func (s *Server) startLocked(cfg *config.Config) error {
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		// ReadTimeout/WriteTimeout не задаются: выгрузка и загрузка образов длятся долго.
		MaxHeaderBytes: 64 << 10,
		ErrorLog:       slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	scheme := "http"
	if cfg.Server.TLS.Enabled {
		scheme = "https"
		srv.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return s.cert.Load(), nil
			},
			NextProtos: []string{"h2", "http/1.1"},
		}
		ln = tls.NewListener(ln, srv.TLSConfig)
	}
	s.srv, s.addr, s.listenKey = srv, ln.Addr(), listenKey(cfg)
	errCh := make(chan error, 1)
	s.serveErr = errCh
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	s.log.Info("listening", "url", fmt.Sprintf("%s://%s/", scheme, ln.Addr()), "auth", cfg.Server.Auth.Basic.Enabled)
	if !cfg.Server.IsLoopback() && !cfg.Server.Auth.Basic.Enabled {
		s.log.Warn("panel is exposed on a non-loopback address WITHOUT authentication", "listen", cfg.Server.Listen)
	}
	if !cfg.Server.IsLoopback() && cfg.Server.Auth.Basic.Enabled && !cfg.Server.TLS.Enabled {
		s.log.Warn("basic auth over plain HTTP on a non-loopback address: credentials are sent in clear text")
	}
	return nil
}

func (s *Server) stopLocked(timeout time.Duration) {
	if s.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		s.log.Warn("graceful shutdown timed out, closing connections", "err", err)
		_ = s.srv.Close()
	}
	if err := <-s.serveErr; err != nil {
		s.log.Error("server error", "err", err)
	}
	s.srv = nil
}

// Apply применяет новую конфигурацию без остановки процесса. Реестры, пользователи,
// уровень журнала и сертификат переключаются атомарно; листенер перезапускается,
// только если изменились адрес или режим TLS. При ошибке остаётся старое состояние.
func (s *Server) Apply(l *config.Loaded) error {
	cfg := l.Config
	st, err := s.buildState(cfg)
	if err != nil {
		return err
	}
	old := s.st.Load()
	oldCert := s.cert.Load()
	if err := s.reloadCert(cfg); err != nil {
		return err
	}
	s.st.Store(st)
	s.applyLogLevel(cfg)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil || listenKey(cfg) == s.listenKey {
		return nil
	}
	s.log.Info("listener settings changed, restarting", "from", s.listenKey, "to", listenKey(cfg))
	s.stopLocked(old.cfg.Server.ShutdownTimeout)
	if err := s.startLocked(cfg); err != nil {
		s.log.Error("cannot start new listener, rolling back", "err", err)
		s.st.Store(old)
		s.cert.Store(oldCert)
		s.applyLogLevel(old.cfg)
		if rerr := s.startLocked(old.cfg); rerr != nil {
			return fmt.Errorf("new listener: %v; rollback failed: %w", err, rerr)
		}
		return err
	}
	return nil
}

// Run запускает сервер и блокируется до отмены контекста.
func (s *Server) Run(ctx context.Context) error {
	if err := s.Start(); err != nil {
		return err
	}
	<-ctx.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked(s.st.Load().cfg.Server.ShutdownTimeout)
	return nil
}

// registryNames — имена реестров в порядке конфигурации.
func (st *state) registryNames() []string {
	out := append([]string(nil), st.order...)
	if out == nil {
		out = []string{}
	}
	return out
}
