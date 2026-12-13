package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ErrReadOnly — запись в реестр запрещена конфигурацией.
var ErrReadOnly = errors.New("registry is read-only")

// ErrContainerAPIUnsupported — операция требует провайдерский Container API,
// который не настроен для этого реестра.
var ErrContainerAPIUnsupported = errors.New("registry has no containerAPI configured")

// ErrGCInProgress — сборка мусора уже выполняется (409 от провайдера).
var ErrGCInProgress = errors.New("garbage collection is already in progress")

// ErrorDetail — элемент ответа об ошибке по спецификации distribution.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error — ошибка, полученная от реестра.
type Error struct {
	StatusCode int
	Op         string
	Message    string
	Details    []ErrorDetail
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d %s", e.Op, e.StatusCode, http.StatusText(e.StatusCode))
	for _, d := range e.Details {
		fmt.Fprintf(&b, "; %s: %s", d.Code, d.Message)
	}
	if len(e.Details) == 0 && e.Message != "" {
		fmt.Fprintf(&b, "; %s", e.Message)
	}
	return b.String()
}

// StatusCode извлекает HTTP-код из ошибки реестра (0 — не ошибка реестра).
func StatusCode(err error) int {
	var re *Error
	if errors.As(err, &re) {
		return re.StatusCode
	}
	return 0
}

// HasCode — содержит ли ошибка указанный код distribution (например MANIFEST_UNKNOWN).
func HasCode(err error, code string) bool {
	var re *Error
	if errors.As(err, &re) {
		for _, d := range re.Details {
			if d.Code == code {
				return true
			}
		}
	}
	return false
}

func readError(resp *http.Response, op string) error {
	e := &Error{StatusCode: resp.StatusCode, Op: op}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	var body struct {
		Errors []ErrorDetail `json:"errors"`
	}
	if json.Unmarshal(b, &body) == nil && len(body.Errors) > 0 {
		e.Details = body.Errors
	} else if resp.Request == nil || resp.Request.Method != http.MethodHead {
		e.Message = strings.TrimSpace(string(b))
		if len(e.Message) > 300 {
			e.Message = e.Message[:300] + "…"
		}
	}
	return e
}
