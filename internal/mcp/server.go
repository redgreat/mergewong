package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/redgreat/mergewong/internal/config"
	"github.com/redgreat/mergewong/internal/models"
	"github.com/redgreat/mergewong/internal/services"
)

const maxBody = 1 << 20
const latestProtocolVersion = "2025-06-18"

type Server struct {
	auth           *services.AuthService
	sync           *services.SyncService
	connections    *services.ConnectionService
	db             *services.DBService
	allowedOrigins []string
}

func NewServer(allowedOrigins ...string) *Server {
	return &Server{
		auth:           services.NewAuthService(),
		sync:           services.NewSyncService(),
		connections:    services.NewConnectionService(),
		db:             services.NewDBService(),
		allowedOrigins: allowedOrigins,
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcOutcome struct {
	notify bool
	body   map[string]any
}

// Handle 处理 POST /mcp。GET/DELETE 不提供服务端流，按规范返回 405。
func (s *Server) Handle(c *gin.Context) {
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", "POST")
		writeJSON(c, http.StatusMethodNotAllowed, rpcError(nil, -32000, "请使用 POST /mcp"))
		return
	}
	if !originAllowed(c.GetHeader("Origin"), s.allowedOrigins) {
		writeJSON(c, http.StatusForbidden, rpcError(nil, -32000, "Origin 不在 MCP 允许列表中"))
		return
	}
	if version := strings.TrimSpace(c.GetHeader("MCP-Protocol-Version")); version != "" && !supportedVersion(version) {
		writeJSON(c, http.StatusBadRequest, rpcError(nil, -32000, "不支持的 MCP-Protocol-Version"))
		return
	}

	key := accessKey(c)
	if key == "" {
		writeJSON(c, http.StatusUnauthorized, rpcError(nil, -32001, "缺少访问密钥"))
		return
	}
	user, err := s.auth.GetUserByMCPKey(key)
	if err != nil {
		log.Printf("MCP 认证失败 ip=%s", c.ClientIP())
		writeJSON(c, http.StatusUnauthorized, rpcError(nil, -32001, "访问密钥无效"))
		return
	}

	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBody+1))
	if err != nil {
		writeJSON(c, http.StatusBadRequest, rpcError(nil, -32700, "无法读取请求"))
		return
	}
	if len(body) > maxBody {
		writeJSON(c, http.StatusRequestEntityTooLarge, rpcError(nil, -32700, "请求过大"))
		return
	}

	reqs, batch, err := parseRequests(body)
	if err != nil {
		writeJSON(c, http.StatusBadRequest, rpcError(nil, -32700, "请求不是合法的 JSON-RPC"))
		return
	}

	var responses []map[string]any
	for _, req := range reqs {
		auditWriteToolCall(user, c, req)
		out := s.dispatch(user, req)
		if !out.notify {
			responses = append(responses, out.body)
		}
	}
	if len(responses) == 0 {
		c.Status(http.StatusAccepted)
		return
	}
	if batch {
		writeJSON(c, http.StatusOK, responses)
		return
	}
	writeJSON(c, http.StatusOK, responses[0])
}

func (s *Server) dispatch(user *models.User, req rpcRequest) rpcOutcome {
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		return rpcOutcome{body: rpcError(req.ID, -32600, "jsonrpc 必须是 2.0")}
	}
	if !hasID(req.ID) {
		if strings.HasPrefix(req.Method, "notifications/") || req.Method == "notifications/initialized" {
			return rpcOutcome{notify: true}
		}
		if req.Method == "" {
			return rpcOutcome{body: rpcError(req.ID, -32600, "缺少方法和 id")}
		}
		return rpcOutcome{notify: true}
	}

	params, err := objectParams(req.Params)
	if err != nil {
		return rpcOutcome{body: rpcError(req.ID, -32602, "params 必须是对象")}
	}

	switch req.Method {
	case "initialize":
		return rpcOutcome{body: rpcResult(req.ID, initializeResult(params))}
	case "ping", "notifications/ping":
		return rpcOutcome{body: rpcResult(req.ID, map[string]any{})}
	case "resources/list":
		return rpcOutcome{body: rpcResult(req.ID, map[string]any{"resources": []any{}})}
	case "resources/templates/list":
		return rpcOutcome{body: rpcResult(req.ID, map[string]any{"resourceTemplates": []any{}})}
	case "prompts/list":
		return rpcOutcome{body: rpcResult(req.ID, map[string]any{"prompts": []any{}})}
	case "tools/list":
		return rpcOutcome{body: rpcResult(req.ID, map[string]any{"tools": toolDefinitions(user.Role == "admin")})}
	case "tools/call":
		return rpcOutcome{body: rpcResult(req.ID, s.callTool(user, params))}
	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return rpcOutcome{body: rpcResult(req.ID, map[string]any{})}
		}
		return rpcOutcome{body: rpcError(req.ID, -32601, "未知方法: "+req.Method)}
	}
}

func (s *Server) callTool(user *models.User, params map[string]any) map[string]any {
	name, _ := params["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return toolError("缺少工具名")
	}
	args, err := argumentObject(params["arguments"])
	if err != nil {
		return toolError(err.Error())
	}
	payload, err := s.executeTool(user, name, args)
	if err != nil {
		return toolError(err.Error())
	}
	return toolText(payload)
}

func auditWriteToolCall(user *models.User, c *gin.Context, req rpcRequest) {
	if req.Method != "tools/call" {
		return
	}
	var params struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || !isWriteTool(params.Name) {
		return
	}
	log.Printf("MCP 写工具调用 user_id=%d username=%q tool=%s ip=%s", user.ID, user.Username, params.Name, c.ClientIP())
}

func initializeResult(params map[string]any) map[string]any {
	version := latestProtocolVersion
	if requested, _ := params["protocolVersion"].(string); supportedVersion(requested) {
		version = requested
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "mergewong", "version": config.Version},
		"instructions":    "MergeWong 数据库同步。只读用户只能查询。create_task 是初始版本：创建后任务停用并等待预检查。repair_time_range 按时间段补目标缺少的行；若实时同步原本在运行，补数结束后会自动恢复。",
	}
}

func supportedVersion(version string) bool {
	switch version {
	case "2025-03-26", latestProtocolVersion:
		return true
	default:
		return false
	}
}

func originAllowed(origin string, allowed []string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	normalized := normalizeOrigin(origin)
	if normalized == "" {
		return false
	}
	for _, item := range allowed {
		if normalizeOrigin(item) == normalized {
			return true
		}
	}
	return false
}

func normalizeOrigin(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + hostWithoutDefaultPort(scheme, parsed.Host)
}

func hostWithoutDefaultPort(scheme, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	switch scheme {
	case "http":
		return strings.TrimSuffix(host, ":80")
	case "https":
		return strings.TrimSuffix(host, ":443")
	default:
		return host
	}
}

func accessKey(c *gin.Context) string {
	if key := strings.TrimSpace(c.GetHeader("X-Access-Key")); key != "" {
		return key
	}
	auth := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func parseRequests(body []byte) ([]rpcRequest, bool, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, false, errors.New("empty")
	}
	if trimmed[0] == '[' {
		var reqs []rpcRequest
		if err := json.Unmarshal(trimmed, &reqs); err != nil {
			return nil, true, err
		}
		if len(reqs) == 0 {
			return nil, true, errors.New("empty batch")
		}
		return reqs, true, nil
	}
	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return nil, false, err
	}
	return []rpcRequest{req}, false, nil
}

func objectParams(raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}, nil
	}
	var params map[string]any
	if err := json.Unmarshal(trimmed, &params); err != nil {
		return nil, err
	}
	if params == nil {
		return map[string]any{}, nil
	}
	return params, nil
}

func argumentObject(value any) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}
	args, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("arguments 必须是对象")
	}
	return args, nil
}

func hasID(id json.RawMessage) bool {
	trimmed := bytes.TrimSpace(id)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func rpcResult(id json.RawMessage, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": normalizeID(id), "result": result}
}

func rpcError(id json.RawMessage, code int, message string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      normalizeID(id),
		"error":   map[string]any{"code": code, "message": message},
	}
}

func normalizeID(id json.RawMessage) json.RawMessage {
	if !hasID(id) {
		return json.RawMessage("null")
	}
	return id
}

func toolText(payload any) map[string]any {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return toolError("结果无法序列化")
	}
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(encoded)}},
	}
}

func toolError(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": message}},
		"isError": true,
	}
}

func writeJSON(c *gin.Context, status int, body any) {
	c.JSON(status, body)
}
