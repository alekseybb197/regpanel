package mcp

import (
	"context"
	"encoding/json"
)

// Server — реализация MCP поверх JSON-RPC. Транспорт (stdio, HTTP) лишь
// передаёт сообщения сюда и возвращает ответы наружу.
type Server struct {
	App *App
	// Instructions — необязательная подсказка клиенту в initialize.result.
	Instructions string
}

// Handle обрабатывает одно сообщение. Для уведомлений возвращает nil.
func (s *Server) Handle(ctx context.Context, req *Request) *Response {
	if req.JSONRPC != "2.0" || req.Method == "" {
		return s.errorResponse(req, Errorf(CodeInvalidRequest, "invalid request"))
	}
	switch req.Method {
	case "initialize":
		return s.result(req, s.initialize(req.Params))
	case "notifications/initialized", "notifications/cancelled", "notifications/roots/list_changed":
		return nil // уведомление — ответа нет
	case "ping":
		return s.result(req, map[string]any{})
	case "tools/list":
		return s.result(req, s.toolsList())
	case "tools/call":
		return s.toolsCall(ctx, req)
	default:
		if req.IsNotification() {
			return nil // уведомление не получает ответа даже при неизвестном методе
		}
		return s.errorResponse(req, Errorf(CodeMethodNotFound, "method %q not found", req.Method))
	}
}

func (s *Server) result(req *Request, v any) *Response {
	if req.IsNotification() {
		return nil
	}
	return &Response{JSONRPC: "2.0", ID: req.ID, Result: v}
}

func (s *Server) errorResponse(req *Request, e *RPCError) *Response {
	var id json.RawMessage
	if req != nil && !req.IsNotification() {
		id = req.ID
	}
	return &Response{JSONRPC: "2.0", ID: id, Error: e}
}

type initializeParams struct {
	ProtocolVersion string          `json:"protocolVersion"`
	ClientInfo      json.RawMessage `json:"clientInfo,omitempty"`
	Capabilities    json.RawMessage `json:"capabilities,omitempty"`
}

// negotiateVersion выбирает версию: если клиент предложил поддерживаемую —
// её же, иначе новейшую известную.
func negotiateVersion(want string) string {
	for _, v := range knownVersions {
		if v == want {
			return want
		}
	}
	return ProtocolVersion
}

func (s *Server) initialize(params json.RawMessage) map[string]any {
	var in initializeParams
	_ = DecodeParams(params, &in) // невалидные параметры не мешают handshake
	version := s.App.Version
	if version == "" {
		version = "dev"
	}
	res := map[string]any{
		"protocolVersion": negotiateVersion(in.ProtocolVersion),
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": true},
		},
		"serverInfo": map[string]any{"name": "regpanel", "version": version},
	}
	if s.Instructions != "" {
		res["instructions"] = s.Instructions
	}
	return res
}

func (s *Server) toolsList() map[string]any {
	visible := map[string]bool{}
	for _, n := range s.App.visibleToolNames(s.App.snapshot()) {
		visible[n] = true
	}
	tools := make([]map[string]any, 0, len(visible))
	for _, t := range allTools {
		if !visible[t.name] {
			continue
		}
		item := map[string]any{
			"name":        t.name,
			"title":       t.title,
			"description": t.description,
			"inputSchema": map[string]any(t.schema),
			"annotations": map[string]any{
				"title":           t.title,
				"readOnlyHint":    t.readOnly,
				"destructiveHint": !t.readOnly,
				"idempotentHint":  t.readOnly,
				"openWorldHint":   t.name == "pull_external",
			},
		}
		tools = append(tools, item)
	}
	return map[string]any{"tools": tools}
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) toolsCall(ctx context.Context, req *Request) *Response {
	var in callParams
	if e := DecodeParams(req.Params, &in); e != nil {
		return s.errorResponse(req, e)
	}
	if in.Name == "" {
		return s.errorResponse(req, Errorf(CodeInvalidParams, "tool name is required"))
	}
	var found *tool
	for i := range allTools {
		if allTools[i].name == in.Name {
			found = &allTools[i]
			break
		}
	}
	if found == nil {
		return s.errorResponse(req, Errorf(CodeInvalidParams, "unknown tool %q", in.Name))
	}
	visible := false
	for _, n := range s.App.visibleToolNames(s.App.snapshot()) {
		if n == in.Name {
			visible = true
			break
		}
	}
	if !visible {
		return s.errorResponse(req, Errorf(CodeInvalidParams, "tool %q is disabled by configuration (mcp.readOnly or mcp.tools)", in.Name))
	}
	res, err := found.call(ctx, s.App, in.Arguments)
	if err != nil {
		// Ошибка исполнения инструмента превращается в результат isError.
		res = &toolResult{Text: err.Error(), Structured: map[string]any{"error": err.Error()}, IsError: true}
	}
	if res == nil {
		res = &toolResult{Text: "Готово."}
	}
	if res.Text == "" {
		res.Text = "Готово."
	}
	content := []map[string]any{{"type": "text", "text": res.Text}}
	out := map[string]any{"content": content}
	if res.Structured != nil {
		out["structuredContent"] = res.Structured
	}
	if res.IsError {
		out["isError"] = true
	}
	return s.result(req, out)
}

// notificationMessage строит JSON уведомления (например,
// notifications/tools/list_changed после hot-reload конфигурации).
func notificationMessage(method string) ([]byte, error) {
	return json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
}
