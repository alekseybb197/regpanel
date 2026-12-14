// Package mcp — сервер Model Context Protocol для regpanel: JSON-RPC 2.0 на
// стандартной библиотеке и два транспорта (stdio и stateless HTTP).
package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Коды ошибок JSON-RPC 2.0.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// ProtocolVersion — версия MCP по умолчанию, если клиент не предложил известную.
const ProtocolVersion = "2025-06-18"

// knownVersions — поддерживаемые версии протокола (порядок — от новой к старой).
var knownVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// defaultMaxMessage ограничивает размер входящего сообщения. Без лимита
// единственный злонамеренный клиент мог бы занять память процессу.
const defaultMaxMessage = 8 << 20

// Request — входящее JSON-RPC-сообщение (запрос или уведомление).
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification сообщает, что ответ не отправляется (id отсутствует).
func (r *Request) IsNotification() bool { return len(r.ID) == 0 }

// Response — исходящее JSON-RPC-сообщение (ответ или ошибка).
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError — ошибка JSON-RPC.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("jsonrpc %d: %s", e.Code, e.Message) }

// Errorf создаёт RPCError.
func Errorf(code int, format string, args ...any) *RPCError {
	return &RPCError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ParseMessage разбирает одно JSON-RPC-сообщение.
//
// Поддерживается только одиночный объект: batch в MCP 2025-06-18 удалён, а
// массив отвергается как невалидный запрос. Ограничение размера — maxLen.
func ParseMessage(data []byte, maxLen int) (*Request, *RPCError) {
	if maxLen <= 0 {
		maxLen = defaultMaxMessage
	}
	if len(data) > maxLen {
		return nil, Errorf(CodeInvalidRequest, "message too large (%d bytes, limit %d)", len(data), maxLen)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, Errorf(CodeParseError, "empty message")
	}
	if trimmed[0] == '[' {
		return nil, Errorf(CodeInvalidRequest, "batch requests are not supported")
	}
	if trimmed[0] != '{' {
		return nil, Errorf(CodeParseError, "message must be a JSON object")
	}
	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return nil, Errorf(CodeParseError, "invalid JSON: %v", err)
	}
	if req.JSONRPC != "2.0" {
		return nil, Errorf(CodeInvalidRequest, "jsonrpc must be \"2.0\"")
	}
	if req.Method == "" {
		return nil, Errorf(CodeInvalidRequest, "method is required")
	}
	if len(req.ID) > 0 && !validID(req.ID) {
		return nil, Errorf(CodeInvalidRequest, "id must be a string or a number")
	}
	return &req, nil
}

// validID проверяет форму id: строка, число или null. Массивы и объекты запрещены.
func validID(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return false
	}
	switch t[0] {
	case '"':
		var s string
		return json.Unmarshal(t, &s) == nil
	case 'n': // null
		return string(t) == "null"
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		return json.Unmarshal(t, &n) == nil
	}
	return false
}

// DecodeParams разбирает params в out. Пустые params допустимы.
func DecodeParams(params json.RawMessage, out any) *RPCError {
	p := bytes.TrimSpace(params)
	if len(p) == 0 || string(p) == "null" {
		return nil
	}
	if p[0] != '{' {
		return Errorf(CodeInvalidParams, "params must be an object")
	}
	if err := json.Unmarshal(p, out); err != nil {
		return Errorf(CodeInvalidParams, "invalid params: %v", err)
	}
	return nil
}
