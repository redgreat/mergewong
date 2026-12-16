package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redgreat/mergewong/internal/models"
)

func TestViewerCannotSeeOrCallWrites(t *testing.T) {
	server := &Server{}
	user := &models.User{Role: "viewer"}
	listed := server.dispatch(user, rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/list"})
	tools := listed.body["result"].(map[string]any)["tools"].([]map[string]any)
	if len(tools) == 0 {
		t.Fatal("只读用户应该能看到查询工具")
	}
	for _, tool := range tools {
		if isWriteTool(tool["name"].(string)) {
			t.Fatalf("只读用户不应看到 %s", tool["name"])
		}
	}

	called := server.dispatch(user, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`2`),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"create_task","arguments":{}}`),
	})
	result := called.body["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("只读用户调用创建应失败: %#v", result)
	}
}

func TestAdminToolListIncludesCreate(t *testing.T) {
	listed := (&Server{}).dispatch(&models.User{Role: "admin"}, rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/list"})
	tools := listed.body["result"].(map[string]any)["tools"].([]map[string]any)
	found := false
	for _, tool := range tools {
		if tool["name"] == "create_task" {
			found = true
		}
	}
	if !found {
		t.Fatal("管理员应能看到 create_task")
	}
}

func TestInitializeEchoesProtocol(t *testing.T) {
	out := (&Server{}).dispatch(&models.User{Role: "viewer"}, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`"abc"`),
		Method:  "initialize",
		Params:  json.RawMessage(`{"protocolVersion":"2025-03-26"}`),
	})
	result := out.body["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocol = %v", result["protocolVersion"])
	}
	if string(out.body["id"].(json.RawMessage)) != `"abc"` {
		t.Fatalf("id = %s", out.body["id"])
	}
}

func TestInitializeUnsupportedUsesLatest(t *testing.T) {
	out := (&Server{}).dispatch(&models.User{Role: "viewer"}, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "initialize",
		Params:  json.RawMessage(`{"protocolVersion":"2024-11-05"}`),
	})
	result := out.body["result"].(map[string]any)
	if result["protocolVersion"] != latestProtocolVersion {
		t.Fatalf("protocol = %v", result["protocolVersion"])
	}
}

func TestNotificationHasNoResponse(t *testing.T) {
	out := (&Server{}).dispatch(&models.User{Role: "viewer"}, rpcRequest{Method: "notifications/initialized"})
	if !out.notify {
		t.Fatal("initialized 通知不应返回结果")
	}
}

func TestCreateTaskInitialShape(t *testing.T) {
	task, tables, note, err := buildCreateTask(7, map[string]any{
		"name":            "订单同步",
		"source_db":       "客户中心",
		"target_db":       "订单中心",
		"sync_type":       "full_cdc",
		"schedule_type":   "cron",
		"cron_expression": "* * * * *",
		"tables":          []any{map[string]any{"source_table": "tb_datapermission", "target_table": "tb_custmanager"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.ScheduleType != "manual" || task.UserID != 7 || note == "" {
		t.Fatalf("task=%+v note=%s", task, note)
	}
	if len(tables) != 1 || tables[0].SourceTable != "tb_datapermission" {
		t.Fatalf("tables=%+v", tables)
	}

	_, _, _, err = buildCreateTask(1, map[string]any{
		"name": "全量", "source_db": "a", "target_db": "b", "sync_type": "full",
		"tables": []any{map[string]any{"source_table": "t1", "target_table": "t2"}},
	})
	if err == nil {
		t.Fatal("full 任务缺少调度方式时应失败")
	}

	scheduled, _, _, err := buildCreateTask(1, map[string]any{
		"name": "全量", "source_db": "a", "target_db": "b", "sync_type": "full",
		"schedule_type": "interval", "interval_minutes": 5,
		"truncate_before_sync": false,
		"tables":               []any{map[string]any{"source_table": "t1", "target_table": "t2", "ignored_fields": []any{"note"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if scheduled.IntervalMinutes != 5 || scheduled.TruncateBeforeSync || scheduled.ScheduleType != "interval" {
		t.Fatalf("scheduled=%+v", scheduled)
	}
}

func TestRepairTimeRangeValidation(t *testing.T) {
	server := &Server{}
	user := &models.User{Role: "viewer"}
	out := server.dispatch(user, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"repair_time_range","arguments":{"task_id":1,"from":"2026-12-15 13:00:00","to":"2026-12-16 13:00:00","tables":[{"source_table":"a","cutoff_column":"updated_at"}]}}`),
	})
	result := out.body["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("只读用户不应能补数: %#v", result)
	}

	_, err := server.repairTimeRange(map[string]any{
		"task_id": float64(1),
		"from":    "2026-12-16 13:00:00",
		"to":      "2026-12-15 13:00:00",
		"tables":  []any{map[string]any{"source_table": "a", "cutoff_column": "updated_at"}},
	})
	if err == nil || !strings.Contains(err.Error(), "早于") {
		t.Fatalf("err=%v", err)
	}
}

func TestRepairTableCutoffs(t *testing.T) {
	task := &models.SyncTask{TaskTables: []models.SyncTaskTable{{ID: 28, SourceTable: "tb_datapermission"}}}
	cutoffs, err := repairTableCutoffs(task, []any{map[string]any{"source_table": "tb_datapermission", "cutoff_column": "LastUpdateTime"}})
	if err != nil {
		t.Fatal(err)
	}
	if cutoffs[28] != "LastUpdateTime" {
		t.Fatalf("%v", cutoffs)
	}
	if _, err := repairTableCutoffs(task, []any{map[string]any{"source_table": "missing", "cutoff_column": "id"}}); err == nil {
		t.Fatal("未知表应失败")
	}
}

func TestProtocolConversation(t *testing.T) {
	body := []byte(`[{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":7,"method":"tools/list"},{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"missing_tool","arguments":{}}}]`)
	reqs, batch, err := parseRequests(body)
	if err != nil || !batch || len(reqs) != 3 {
		t.Fatalf("batch=%v err=%v len=%d", batch, err, len(reqs))
	}
	server := &Server{}
	user := &models.User{Role: "admin"}
	responses := 0
	for _, req := range reqs {
		out := server.dispatch(user, req)
		if out.notify {
			continue
		}
		responses++
		if req.Method == "tools/call" && out.body["result"].(map[string]any)["isError"] != true {
			t.Fatal("未知工具应返回工具错误")
		}
	}
	if responses != 2 {
		t.Fatalf("responses=%d", responses)
	}
	if _, _, err := parseRequests([]byte(`{`)); err == nil {
		t.Fatal("坏 JSON 应解析失败")
	}
}

func TestPostRequiresKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/mcp", (&Server{}).Handle)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRedactConnectionError(t *testing.T) {
	got := redactSecrets("Error 1045: Access denied for user 'app:s3cret@tcp(10.0.0.1:3306)'")
	if strings.Contains(got, "s3cret") {
		t.Fatal(got)
	}
}

func TestGetMethodNotAllowed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/mcp", (&Server{}).Handle)
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status=%d", rec.Code)
	}
}

func TestWriteToolsAreMarkedDestructive(t *testing.T) {
	for _, tool := range toolDefinitions(true) {
		annotations := tool["annotations"].(map[string]any)
		name := tool["name"].(string)
		if isWriteTool(name) && annotations["destructiveHint"] != true {
			t.Fatalf("%s 应标记 destructiveHint", name)
		}
		if !isWriteTool(name) && annotations["readOnlyHint"] != true {
			t.Fatalf("%s 应标记 readOnlyHint", name)
		}
	}
}

func TestOriginAllowed(t *testing.T) {
	if !originAllowed("", nil) {
		t.Fatal("无 Origin 的非浏览器客户端应允许")
	}
	if originAllowed("https://example.com", nil) {
		t.Fatal("未配置允许列表时浏览器 Origin 应拒绝")
	}
	if originAllowed("https://evil.example", []string{"https://mcp.example.com"}) {
		t.Fatal("不在允许列表的 Origin 应拒绝")
	}
	if !originAllowed("https://mcp.example.com", []string{"https://mcp.example.com"}) {
		t.Fatal("显式允许列表应放行")
	}
}

func TestAccessKeyIgnoresQueryString(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/mcp?access_key=abcdef", nil)
	if got := accessKey(ctx); got != "" {
		t.Fatalf("query key = %q", got)
	}
	ctx.Request.Header.Set("X-Access-Key", "abc")
	if got := accessKey(ctx); got != "abc" {
		t.Fatalf("header key = %q", got)
	}
}

func TestCreateTaskDoesNotTruncateByDefault(t *testing.T) {
	task, _, _, err := buildCreateTask(1, map[string]any{
		"name": "全量", "source_db": "a", "target_db": "b", "sync_type": "full",
		"schedule_type": "manual",
		"tables":        []any{map[string]any{"source_table": "t1", "target_table": "t2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.TruncateBeforeSync {
		t.Fatal("MCP 创建任务默认不应清空目标表")
	}
}
