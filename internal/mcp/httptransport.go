package mcp

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/alekseybb197/regpanel/internal/config"
)

// HTTPHandler — stateless Streamable HTTP транспорт MCP: POST /mcp, один
// JSON-RPC-ответ на запрос, 202 на уведомление. Сессий и SSE нет; это осознанное
// ограничение первой версии (см. docs/mcp.md).
//
// Аутентификация выполняется здесь, а не в middleware панели:
//   - mcp.auth.tokens заданы → обязателен Bearer;
//   - иначе, если включён Basic панели → принимается Basic;
//   - иначе обработчик не должен монтироваться (сервер это гарантирует).
type HTTPHandler struct {
	Server *Server
	Logger *slog.Logger
	Bearer *bearerAuth
	// Basic — проверка Basic-аутентификации панели (nil — выключена).
	Basic func(user, pass string) bool
	// AllowAnonymous — разрешить запросы без учётных данных (loopback).
	AllowAnonymous bool
	Limiter        *AuthLimiter
	MaxBody        int64
}

// NewHTTPHandler собирает обработчик; при ошибке в токенах возвращает ошибку.
// allowAnonymous допускает запросы без учётных данных — только когда ни токены,
// ни Basic панели не заданы и сервер слушает loopback.
func NewHTTPHandler(srv *Server, cfg config.MCP, log *slog.Logger, basic func(user, pass string) bool, allowAnonymous bool) (*HTTPHandler, error) {
	h := &HTTPHandler{Server: srv, Logger: log, Basic: basic, MaxBody: defaultMaxMessage, Limiter: newAuthLimiter()}
	if len(cfg.Auth.Tokens) > 0 {
		b, err := newBearerAuth(cfg.Auth.Tokens)
		if err != nil {
			return nil, err
		}
		h.Bearer = b
	} else if basic == nil && allowAnonymous {
		h.AllowAnonymous = true
	}
	return h, nil
}

func (h *HTTPHandler) log() *slog.Logger {
	if h.Logger == nil {
		return slog.Default()
	}
	return h.Logger
}

func (h *HTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.writeError(w, http.StatusMethodNotAllowed, "MCP endpoint accepts POST only")
		return
	}
	// Origin проверяется для всех запросов, включая неаутентифицированные:
	// это защита от DNS rebinding, а не авторизация.
	if !originAllowed(r) {
		h.log().Warn("mcp: rejected request with mismatched Origin", "origin", r.Header.Get("Origin"), "host", r.Host)
		h.writeError(w, http.StatusForbidden, "origin mismatch")
		return
	}
	if !h.authorized(w, r) {
		return
	}
	max := h.MaxBody
	if max <= 0 {
		max = defaultMaxMessage
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		h.writeRPC(w, http.StatusBadRequest, &Response{JSONRPC: "2.0", Error: Errorf(CodeInvalidRequest, "request body too large or unreadable")})
		return
	}
	req, perr := ParseMessage(body, int(max))
	if perr != nil {
		h.writeRPC(w, http.StatusOK, &Response{JSONRPC: "2.0", Error: perr})
		return
	}
	resp := h.Server.Handle(r.Context(), req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	h.writeRPC(w, http.StatusOK, resp)
}

// authorized проверяет Bearer (если настроен) либо Basic панели.
func (h *HTTPHandler) authorized(w http.ResponseWriter, r *http.Request) bool {
	if h.Bearer == nil && h.AllowAnonymous {
		return true
	}
	ip := clientIP(r)
	if h.Limiter != nil {
		if rest := h.Limiter.blocked(ip); rest > 0 {
			w.Header().Set("Retry-After", restSeconds(rest))
			h.writeError(w, http.StatusTooManyRequests, "too many failed authentication attempts")
			return false
		}
	}
	if h.Bearer != nil {
		token := bearerToken(r)
		if name := h.Bearer.verify(token); name != "" {
			if h.Limiter != nil {
				h.Limiter.reset(ip)
			}
			return true
		}
		if token != "" && h.Limiter != nil {
			h.Limiter.fail(ip)
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="regpanel-mcp"`)
		h.writeError(w, http.StatusUnauthorized, "invalid or missing bearer token")
		return false
	}
	if h.Basic != nil {
		if user, pass, ok := r.BasicAuth(); ok && h.Basic(user, pass) {
			if h.Limiter != nil {
				h.Limiter.reset(ip)
			}
			return true
		} else if ok && h.Limiter != nil {
			h.Limiter.fail(ip)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="regpanel"`)
		h.writeError(w, http.StatusUnauthorized, "authentication required")
		return false
	}
	h.writeError(w, http.StatusForbidden, "authentication is not configured for MCP")
	return false
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return ""
}

func (h *HTTPHandler) writeRPC(w http.ResponseWriter, status int, resp *Response) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *HTTPHandler) writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
