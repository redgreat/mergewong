package mcp

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/redgreat/mergewong/internal/models"
	"github.com/redgreat/mergewong/internal/scheduler"
	"github.com/redgreat/mergewong/internal/services"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

var errReadOnly = errors.New("当前用户是只读角色，不能修改")

func toolDefinitions(includeWrite bool) []map[string]any {
	read := []map[string]any{
		toolDef("list_tasks", "分页查看同步任务。返回运行状态、校验状态、延迟和表名，不含字段映射详情。", map[string]any{
			"page":      map[string]any{"type": "integer", "description": "页码，从 1 开始"},
			"page_size": map[string]any{"type": "integer", "description": "每页条数，最大 50"},
			"keyword":   map[string]any{"type": "string", "description": "按任务名模糊筛选"},
		}, nil, true),
		toolDef("get_task", "查看一个任务的状态、调度、校验结果、表映射和 Binlog 位点。", map[string]any{
			"task_id": map[string]any{"type": "integer", "description": "任务 ID"},
		}, []string{"task_id"}, true),
		toolDef("get_task_validation", "查看任务校验状态，以及每张表的预检查进度、主键和进度说明。", map[string]any{
			"task_id": map[string]any{"type": "integer", "description": "任务 ID"},
		}, []string{"task_id"}, true),
		toolDef("list_task_logs", "查看任务执行日志，按时间倒序。", map[string]any{
			"task_id":   map[string]any{"type": "integer", "description": "任务 ID"},
			"page":      map[string]any{"type": "integer", "description": "页码，从 1 开始"},
			"page_size": map[string]any{"type": "integer", "description": "每页条数，最大 50"},
		}, []string{"task_id"}, true),
		toolDef("list_connections", "查看数据库连接，不返回密码。", map[string]any{
			"page":      map[string]any{"type": "integer", "description": "页码，从 1 开始"},
			"page_size": map[string]any{"type": "integer", "description": "每页条数，最大 50"},
		}, nil, true),
		toolDef("list_connection_tables", "列出某个已保存连接里的表，便于创建任务前确认表名。", map[string]any{
			"connection": map[string]any{"type": "string", "description": "连接名称"},
		}, []string{"connection"}, true),
		toolDef("list_repair_jobs", "查看任务的数据修复记录，包括时间段对比和补数进度。", map[string]any{
			"task_id": map[string]any{"type": "integer", "description": "任务 ID"},
		}, []string{"task_id"}, true),
		toolDef("list_repair_diffs", "查看某次对比或补数的差异明细；较长字段值会截断。", map[string]any{
			"job_id":    map[string]any{"type": "integer", "description": "修复记录 ID"},
			"page":      map[string]any{"type": "integer", "description": "页码，从 1 开始"},
			"page_size": map[string]any{"type": "integer", "description": "每页条数，最大 20"},
		}, []string{"job_id"}, true),
	}
	if !includeWrite {
		return read
	}
	write := []map[string]any{
		toolDef("create_connection", "添加数据库连接。会先测试连通性，成功后才能保存。不回显密码。", map[string]any{
			"name":     map[string]any{"type": "string", "description": "连接名称，最多 50 字"},
			"type":     map[string]any{"type": "string", "enum": []string{"mysql", "postgres", "sqlserver"}, "description": "数据库类型"},
			"usage":    map[string]any{"type": "string", "enum": []string{"source", "target", "both"}, "description": "用途"},
			"host":     map[string]any{"type": "string", "description": "主机"},
			"port":     map[string]any{"type": "integer", "description": "端口"},
			"database": map[string]any{"type": "string", "description": "库名"},
			"username": map[string]any{"type": "string", "description": "用户名"},
			"password": map[string]any{"type": "string", "description": "密码"},
			"charset":  map[string]any{"type": "string", "description": "字符集，默认 utf8mb4"},
		}, []string{"name", "type", "usage", "host", "port", "database", "username", "password"}, false),
		toolDef("repair_time_range", "按时间段把目标缺少的行补回去。先对比再写入，默认只补目标没有的行。include_mismatches 为 true 时同时覆盖字段不一致的行。实时同步如果正在运行会先暂停，补数结束后自动恢复。", map[string]any{
			"task_id": map[string]any{"type": "integer", "description": "任务 ID"},
			"from":    map[string]any{"type": "string", "description": "开始时间，建议 RFC3339 带时区，如 2026-12-15T13:13:00+08:00"},
			"to":      map[string]any{"type": "string", "description": "结束时间，建议 RFC3339 带时区，如 2026-12-16T13:40:00+08:00"},
			"tables": map[string]any{
				"type":        "array",
				"description": "要补的表和时间字段",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"source_table":  map[string]any{"type": "string", "description": "源表名"},
						"cutoff_column": map[string]any{"type": "string", "description": "时间字段，如 LastUpdateTime"},
					},
					"required": []string{"source_table", "cutoff_column"},
				},
			},
			"include_mismatches": map[string]any{"type": "boolean", "description": "是否同时覆盖字段不一致的行，默认 false"},
		}, []string{"task_id", "from", "to", "tables"}, false),
		toolDef("create_task", "创建同步任务的初始版本。创建后任务停用并待校验，不会自动同步。默认同名列对应，可用 field_mapping 改名。预警、批大小和并发使用系统默认，需要这些时再到页面补。cdc 与 full_cdc 固定手动调度。truncate_before_sync 默认 false；只有显式传 true 时，将来启用后的全量阶段才会清空目标表。", map[string]any{
			"name":                 map[string]any{"type": "string", "description": "任务名称"},
			"source_db":            map[string]any{"type": "string", "description": "源连接名称"},
			"target_db":            map[string]any{"type": "string", "description": "目标连接名称"},
			"sync_type":            map[string]any{"type": "string", "enum": []string{"full", "cdc", "full_cdc"}, "description": "同步类型"},
			"schedule_type":        map[string]any{"type": "string", "enum": []string{"manual", "interval", "cron"}, "description": "full 必填。cdc 和 full_cdc 会改成 manual"},
			"interval_minutes":     map[string]any{"type": "integer", "description": "schedule_type=interval 时必填，至少 1"},
			"cron_expression":      map[string]any{"type": "string", "description": "schedule_type=cron 时必填，5 段 Cron"},
			"truncate_before_sync": map[string]any{"type": "boolean", "description": "将来全量是否先清空目标表，默认 false"},
			"tables": map[string]any{
				"type":        "array",
				"description": "至少一张表",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"source_table":   map[string]any{"type": "string"},
						"target_table":   map[string]any{"type": "string"},
						"field_mapping":  map[string]any{"type": "object", "description": "源字段到目标字段。省略则按同名列同步", "additionalProperties": map[string]any{"type": "string"}},
						"ignored_fields": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"custom_where":   map[string]any{"type": "string", "description": "源表附加过滤条件"},
					},
					"required": []string{"source_table", "target_table"},
				},
			},
		}, []string{"name", "source_db", "target_db", "sync_type", "tables"}, false),
	}
	return append(read, write...)
}

func toolDef(name, description string, properties map[string]any, required []string, readOnly bool) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	annotations := map[string]any{"readOnlyHint": readOnly}
	if !readOnly {
		annotations["destructiveHint"] = true
		annotations["openWorldHint"] = true
	}
	return map[string]any{
		"name":        name,
		"description": description,
		"inputSchema": schema,
		"annotations": annotations,
	}
}

func isWriteTool(name string) bool {
	switch name {
	case "create_connection", "create_task", "repair_time_range":
		return true
	default:
		return false
	}
}

func (s *Server) executeTool(user *models.User, name string, args map[string]any) (any, error) {
	if isWriteTool(name) && user.Role != "admin" {
		return nil, errReadOnly
	}
	switch name {
	case "list_tasks":
		return s.listTasks(args)
	case "get_task":
		return s.getTask(args)
	case "get_task_validation":
		return s.getTaskValidation(args)
	case "list_task_logs":
		return s.listTaskLogs(args)
	case "list_connections":
		return s.listConnections(args)
	case "list_connection_tables":
		return s.listConnectionTables(args)
	case "list_repair_jobs":
		return s.listRepairJobs(args)
	case "list_repair_diffs":
		return s.listRepairDiffs(args)
	case "repair_time_range":
		return s.repairTimeRange(args)
	case "create_connection":
		return s.createConnection(user, args)
	case "create_task":
		return s.createTask(user, args)
	default:
		return nil, fmt.Errorf("未知工具: %s", name)
	}
}

func (s *Server) listTasks(args map[string]any) (any, error) {
	page, pageSize := pageArgs(args)
	tasks, total, err := s.sync.ListTasks(page, pageSize, stringArg(args, "keyword"))
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(tasks))
	for _, task := range tasks {
		items = append(items, taskSummary(&task))
	}
	return map[string]any{"total": total, "page": page, "page_size": pageSize, "tasks": items}, nil
}

func (s *Server) getTask(args map[string]any) (any, error) {
	task, err := s.loadTask(args)
	if err != nil {
		return nil, err
	}
	return taskDetail(task), nil
}

func (s *Server) getTaskValidation(args map[string]any) (any, error) {
	task, err := s.loadTask(args)
	if err != nil {
		return nil, err
	}
	tables := make([]map[string]any, 0, len(task.TaskTables))
	for _, table := range task.TaskTables {
		tables = append(tables, map[string]any{
			"source_table":       table.SourceTable,
			"target_table":       table.TargetTable,
			"sync_state":         table.SyncState,
			"progress_percent":   table.ProgressPercent,
			"progress_message":   table.ProgressMessage,
			"source_primary_key": table.SourcePrimaryKey,
			"target_primary_key": table.TargetPrimaryKey,
			"snapshot_total":     table.SnapshotTotal,
			"snapshot_processed": table.SnapshotProcessed,
		})
	}
	return map[string]any{
		"task_id":           task.ID,
		"name":              task.Name,
		"status":            taskStatusText(task.Status),
		"validation_status": task.ValidationStatus,
		"runtime_status":    task.RuntimeStatus,
		"tables":            tables,
		"note":              validationNote(task.ValidationStatus),
	}, nil
}

func (s *Server) listTaskLogs(args map[string]any) (any, error) {
	taskID, ok := uintArg(args, "task_id")
	if !ok {
		return nil, errors.New("task_id 必须是正整数")
	}
	if _, err := s.sync.GetTask(taskID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("任务不存在")
		}
		return nil, err
	}
	page, pageSize := pageArgs(args)
	logs, total, err := s.sync.GetTaskLogs(taskID, page, pageSize, nil, nil)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(logs))
	for _, item := range logs {
		items = append(items, map[string]any{
			"id":            item.ID,
			"created_at":    formatTime(item.CreatedAt),
			"event_type":    item.EventType,
			"phase":         item.Phase,
			"status":        item.Status,
			"message":       clip(item.Message, 2000),
			"detail":        clip(item.Detail, 2000),
			"error_detail":  clip(item.ErrorDetail, 2000),
			"rows_affected": item.RowsAffected,
			"duration_ms":   item.Duration,
		})
	}
	return map[string]any{"task_id": taskID, "total": total, "page": page, "page_size": pageSize, "logs": items}, nil
}

func (s *Server) listConnections(args map[string]any) (any, error) {
	page, pageSize := pageArgs(args)
	connections, total, err := s.connections.ListConnections(page, pageSize)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(connections))
	for _, conn := range connections {
		items = append(items, connectionView(conn))
	}
	return map[string]any{"total": total, "page": page, "page_size": pageSize, "connections": items}, nil
}

func (s *Server) listConnectionTables(args map[string]any) (any, error) {
	name := stringArg(args, "connection")
	if name == "" {
		return nil, errors.New("connection 不能为空")
	}
	if _, err := s.connections.GetConnectionByName(name); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("数据库连接 %s 不存在", name)
		}
		return nil, err
	}
	tables, err := s.db.ListTables(name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"connection": name, "tables": tables}, nil
}

func (s *Server) listRepairJobs(args map[string]any) (any, error) {
	taskID, ok := uintArg(args, "task_id")
	if !ok {
		return nil, errors.New("task_id 必须是正整数")
	}
	if _, err := s.sync.GetTask(taskID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("任务不存在")
		}
		return nil, err
	}
	jobs, err := services.NewRepairService().ListJobs(taskID)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, repairJobView(job))
	}
	return map[string]any{"task_id": taskID, "jobs": items}, nil
}

func (s *Server) listRepairDiffs(args map[string]any) (any, error) {
	jobID, ok := uintArg(args, "job_id")
	if !ok {
		return nil, errors.New("job_id 必须是正整数")
	}
	page, pageSize := pageArgs(args)
	if pageSize > 20 {
		pageSize = 20
	}
	diffs, total, err := services.NewRepairService().ListDiffs(jobID, page, pageSize)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(diffs))
	for _, diff := range diffs {
		fields := make([]map[string]any, 0, len(diff.Fields))
		for _, field := range diff.Fields {
			if field.Equal {
				continue
			}
			fields = append(fields, map[string]any{
				"source_field": field.SourceField,
				"target_field": field.TargetField,
				"source_value": mcpDiffValue(field.SourceValue),
				"target_value": mcpDiffValue(field.TargetValue),
			})
		}
		items = append(items, map[string]any{
			"id":           diff.ID,
			"source_table": diff.SourceTable,
			"target_table": diff.TargetTable,
			"source_pk":    diff.SourcePK,
			"diff_type":    diff.DiffType,
			"status":       diff.Status,
			"message":      clip(diff.Message, 500),
			"fields":       fields,
		})
	}
	return map[string]any{"job_id": jobID, "total": total, "page": page, "page_size": pageSize, "diffs": items}, nil
}

func (s *Server) repairTimeRange(args map[string]any) (any, error) {
	taskID, ok := uintArg(args, "task_id")
	if !ok {
		return nil, errors.New("task_id 必须是正整数")
	}
	from, err := services.ParseRepairTime(stringArg(args, "from"))
	if err != nil {
		return nil, fmt.Errorf("from %s", err.Error())
	}
	to, err := services.ParseRepairTime(stringArg(args, "to"))
	if err != nil {
		return nil, fmt.Errorf("to %s", err.Error())
	}
	if !from.Before(to) {
		return nil, errors.New("开始时间必须早于结束时间")
	}
	task, err := s.sync.GetTask(taskID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("任务不存在")
		}
		return nil, err
	}
	cutoffs, err := repairTableCutoffs(task, args["tables"])
	if err != nil {
		return nil, err
	}
	includeMismatches, _ := boolArg(args, "include_mismatches")
	job, err := services.NewRepairService().StartCompare(taskID, services.RepairCompareRequest{
		CutoffFrom:        &from,
		CutoffTime:        &to,
		TableCutoffs:      cutoffs,
		AutoApply:         true,
		IncludeMismatches: includeMismatches,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"job_id":             job.ID,
		"status":             job.Status,
		"from":               from.Format(time.RFC3339),
		"to":                 to.Format(time.RFC3339),
		"include_mismatches": includeMismatches,
		"message":            "已开始按时间段补数。先对比，再写入目标缺少的行。实时同步如果正在运行会暂停，补数结束后会自动恢复。请用 list_repair_jobs 查看进度。",
	}, nil
}

func repairTableCutoffs(task *models.SyncTask, value any) (map[uint]string, error) {
	raw, ok := value.([]any)
	if !ok || len(raw) == 0 {
		return nil, errors.New("tables 至少要有一张表，每项包含 source_table 和 cutoff_column")
	}
	bySource := map[string]uint{}
	for _, table := range task.TaskTables {
		bySource[table.SourceTable] = table.ID
	}
	cutoffs := map[uint]string{}
	for _, item := range raw {
		fields, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("tables 里的每一项都必须是对象")
		}
		source := stringArg(fields, "source_table")
		column := stringArg(fields, "cutoff_column")
		if source == "" || column == "" {
			return nil, errors.New("每张表都要填写 source_table 和 cutoff_column")
		}
		tableID, found := bySource[source]
		if !found {
			return nil, fmt.Errorf("任务里没有源表 %s", source)
		}
		cutoffs[tableID] = column
	}
	return cutoffs, nil
}

func repairJobView(job models.SyncRepairJob) map[string]any {
	return map[string]any{
		"id":                 job.ID,
		"job_type":           job.JobType,
		"status":             job.Status,
		"source_job_id":      job.SourceJobID,
		"from":               formatTimePtr(job.CutoffFrom),
		"to":                 formatTimePtr(job.CutoffTime),
		"auto_apply":         job.AutoApply,
		"include_mismatches": job.IncludeMismatches,
		"total_rows":         job.TotalRows,
		"processed_rows":     job.ProcessedRows,
		"diff_rows":          job.DiffRows,
		"repaired_rows":      job.RepairedRows,
		"progress_percent":   job.ProgressPercent,
		"message":            clip(job.Message, 500),
		"error_detail":       clip(job.ErrorDetail, 1000),
		"started_at":         formatTimePtr(job.StartedAt),
		"finished_at":        formatTimePtr(job.FinishedAt),
	}
}

func (s *Server) createConnection(user *models.User, args map[string]any) (any, error) {
	conn := &models.DatabaseConnection{
		Name:     stringArg(args, "name"),
		Type:     strings.ToLower(stringArg(args, "type")),
		Usage:    strings.ToLower(stringArg(args, "usage")),
		Host:     stringArg(args, "host"),
		Port:     intArg(args, "port", 0),
		Database: stringArg(args, "database"),
		Username: stringArg(args, "username"),
		Password: stringArg(args, "password"),
		Charset:  stringArg(args, "charset"),
		MaxIdle:  10,
		MaxOpen:  100,
		UserID:   user.ID,
	}
	if conn.Name == "" || len([]rune(conn.Name)) > 50 {
		return nil, errors.New("连接名称不能为空，且不能超过 50 字")
	}
	switch conn.Type {
	case "mysql", "postgres", "sqlserver":
	default:
		return nil, errors.New("type 只能是 mysql、postgres 或 sqlserver")
	}
	switch conn.Usage {
	case "source", "target", "both":
	default:
		return nil, errors.New("usage 只能是 source、target 或 both")
	}
	if conn.Host == "" || conn.Database == "" || conn.Username == "" || conn.Password == "" {
		return nil, errors.New("host、database、username、password 都不能为空")
	}
	if conn.Port < 1 || conn.Port > 65535 {
		return nil, errors.New("port 必须在 1 到 65535 之间")
	}
	if conn.Charset == "" {
		conn.Charset = "utf8mb4"
	}
	if err := s.connections.TestConnection(conn); err != nil {
		return nil, fmt.Errorf("连接测试失败: %s", redactSecrets(err.Error()))
	}
	if err := s.connections.CreateConnection(conn); err != nil {
		return nil, fmt.Errorf("创建连接失败: %s", redactSecrets(err.Error()))
	}
	view := connectionView(*conn)
	view["message"] = "连接已创建"
	return view, nil
}

func (s *Server) createTask(user *models.User, args map[string]any) (any, error) {
	task, tables, note, err := buildCreateTask(user.ID, args)
	if err != nil {
		return nil, err
	}
	if err := s.sync.CreateTaskWithTables(task, tables); err != nil {
		return nil, err
	}
	if err := scheduler.GetScheduler().RefreshTask(task); err != nil {
		_ = s.sync.DeleteTask(task.ID)
		return nil, fmt.Errorf("调度配置错误: %s", err.Error())
	}
	s.sync.RecordTaskEvent(task, "task_created", "config", "success", "同步任务已通过 MCP 创建", "", 0, 0)
	result := map[string]any{
		"task_id":           task.ID,
		"name":              task.Name,
		"status":            taskStatusText(task.Status),
		"validation_status": task.ValidationStatus,
		"message":           "任务已创建，当前停用并待校验，不会自动开始同步。预警、批大小和并发使用默认值，可在页面补全后再做预检查。",
	}
	if note != "" {
		result["note"] = note
	}
	return result, nil
}

func (s *Server) loadTask(args map[string]any) (*models.SyncTask, error) {
	taskID, ok := uintArg(args, "task_id")
	if !ok {
		return nil, errors.New("task_id 必须是正整数")
	}
	task, err := s.sync.GetTask(taskID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errors.New("任务不存在")
	}
	return task, err
}

func buildCreateTask(userID uint, args map[string]any) (*models.SyncTask, []models.SyncTaskTable, string, error) {
	name := stringArg(args, "name")
	if name == "" || len([]rune(name)) > 100 {
		return nil, nil, "", errors.New("任务名称不能为空，且不能超过 100 字")
	}
	sourceDB := stringArg(args, "source_db")
	targetDB := stringArg(args, "target_db")
	if sourceDB == "" || targetDB == "" {
		return nil, nil, "", errors.New("source_db 和 target_db 不能为空")
	}
	syncType := strings.ToLower(stringArg(args, "sync_type"))
	switch syncType {
	case "full", "cdc", "full_cdc":
	default:
		return nil, nil, "", errors.New("sync_type 只能是 full、cdc 或 full_cdc")
	}

	note := ""
	schedule := strings.ToLower(stringArg(args, "schedule_type"))
	if syncType == "cdc" || syncType == "full_cdc" {
		if schedule != "" && schedule != "manual" {
			note = "CDC 任务不使用定时调度，已改为手动"
		}
		schedule = "manual"
	}
	if schedule == "" {
		return nil, nil, "", errors.New("full 任务必须指定 schedule_type：manual、interval 或 cron")
	}
	switch schedule {
	case "manual", "interval", "cron":
	default:
		return nil, nil, "", errors.New("schedule_type 只能是 manual、interval 或 cron")
	}

	tables, err := parseTaskTables(args["tables"])
	if err != nil {
		return nil, nil, "", err
	}
	truncate := false
	if value, ok := boolArg(args, "truncate_before_sync"); ok {
		truncate = value
	}
	task := &models.SyncTask{
		Name:               name,
		SourceDB:           sourceDB,
		TargetDB:           targetDB,
		SyncType:           syncType,
		ScheduleType:       schedule,
		IntervalMinutes:    intArg(args, "interval_minutes", 0),
		CronExpression:     stringArg(args, "cron_expression"),
		TruncateBeforeSync: truncate,
		AlertOnError:       true,
		UserID:             userID,
	}
	if schedule != "manual" {
		spec, err := scheduler.ScheduleSpec(task)
		if err != nil {
			return nil, nil, "", err
		}
		if _, err := cron.ParseStandard(spec); err != nil {
			return nil, nil, "", fmt.Errorf("调度表达式不正确: %s", err.Error())
		}
	}
	return task, tables, note, nil
}

func parseTaskTables(value any) ([]models.SyncTaskTable, error) {
	raw, ok := value.([]any)
	if !ok || len(raw) == 0 {
		return nil, errors.New("tables 至少要有一张表，每项包含 source_table 和 target_table")
	}
	tables := make([]models.SyncTaskTable, 0, len(raw))
	for _, item := range raw {
		fields, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("tables 里的每一项都必须是对象")
		}
		source := stringArg(fields, "source_table")
		target := stringArg(fields, "target_table")
		if source == "" || target == "" {
			return nil, errors.New("每张表都要填写 source_table 和 target_table")
		}
		mapping, err := stringMap(fields["field_mapping"])
		if err != nil {
			return nil, err
		}
		ignored, err := stringList(fields["ignored_fields"])
		if err != nil {
			return nil, err
		}
		tables = append(tables, models.SyncTaskTable{
			SourceTable:   source,
			TargetTable:   target,
			FieldMapping:  mapping,
			IgnoredFields: models.StringList(ignored),
			CustomWhere:   stringArg(fields, "custom_where"),
		})
	}
	return tables, nil
}

func taskSummary(task *models.SyncTask) map[string]any {
	names := make([]map[string]string, 0, len(task.TaskTables))
	for _, table := range task.TaskTables {
		names = append(names, map[string]string{"source_table": table.SourceTable, "target_table": table.TargetTable})
	}
	item := map[string]any{
		"id":                task.ID,
		"name":              task.Name,
		"source_db":         task.SourceDB,
		"target_db":         task.TargetDB,
		"sync_type":         task.SyncType,
		"schedule_type":     task.ScheduleType,
		"status":            taskStatusText(task.Status),
		"validation_status": task.ValidationStatus,
		"runtime_status":    task.RuntimeStatus,
		"delay_seconds":     task.DelaySeconds,
		"rows_processed":    task.RowsProcessed,
		"last_run_status":   task.LastRunStatus,
		"last_success_at":   formatTimePtr(task.LastSuccessAt),
		"tables":            names,
	}
	if task.CDCCheckpoint != nil {
		item["binlog_file"] = task.CDCCheckpoint.BinlogFile
		item["binlog_position"] = task.CDCCheckpoint.BinlogPosition
	}
	return item
}

func taskDetail(task *models.SyncTask) map[string]any {
	detail := taskSummary(task)
	detail["cron_expression"] = task.CronExpression
	detail["interval_minutes"] = task.IntervalMinutes
	detail["truncate_before_sync"] = task.TruncateBeforeSync
	detail["last_run_at"] = formatTimePtr(task.LastRunAt)
	detail["last_run_message"] = clip(task.LastRunMessage, 2000)
	tables := make([]map[string]any, 0, len(task.TaskTables))
	for _, table := range task.TaskTables {
		tables = append(tables, map[string]any{
			"source_table":       table.SourceTable,
			"target_table":       table.TargetTable,
			"field_mapping":      table.FieldMapping,
			"ignored_fields":     table.IgnoredFields,
			"custom_where":       table.CustomWhere,
			"sync_state":         table.SyncState,
			"progress_percent":   table.ProgressPercent,
			"progress_message":   table.ProgressMessage,
			"source_primary_key": table.SourcePrimaryKey,
			"target_primary_key": table.TargetPrimaryKey,
		})
	}
	detail["tables"] = tables
	if task.CDCCheckpoint != nil {
		detail["snapshot_completed"] = task.CDCCheckpoint.SnapshotCompleted
		detail["last_event_at"] = formatTimePtr(task.CDCCheckpoint.LastEventAt)
	}
	return detail
}

func connectionView(conn models.DatabaseConnection) map[string]any {
	return map[string]any{
		"id":       conn.ID,
		"name":     conn.Name,
		"type":     conn.Type,
		"usage":    conn.Usage,
		"host":     conn.Host,
		"port":     conn.Port,
		"database": conn.Database,
		"username": conn.Username,
	}
}

func validationNote(status string) string {
	switch status {
	case "pending":
		return "尚未预检查。任务在预检查通过前保持停用。"
	case "failed":
		return "预检查未通过。请在页面查看具体项并修正后再检查。"
	case "passed":
		return "预检查已通过。"
	case "legacy":
		return "这是旧任务，沿用当时保存的配置。"
	default:
		return ""
	}
}

func taskStatusText(status int) string {
	if status == 1 {
		return "enabled"
	}
	return "disabled"
}

func pageArgs(args map[string]any) (int, int) {
	page := intArg(args, "page", 1)
	size := intArg(args, "page_size", 20)
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 50 {
		size = 50
	}
	return page, size
}

func stringArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return strings.TrimSpace(value)
}

func intArg(args map[string]any, key string, fallback int) int {
	value, ok := args[key]
	if !ok || value == nil {
		return fallback
	}
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case string:
		var parsed int
		if _, err := fmt.Sscan(strings.TrimSpace(typed), &parsed); err != nil {
			return fallback
		}
		return parsed
	default:
		return fallback
	}
}

func uintArg(args map[string]any, key string) (uint, bool) {
	value := intArg(args, key, 0)
	if value < 1 {
		return 0, false
	}
	return uint(value), true
}

func boolArg(args map[string]any, key string) (bool, bool) {
	value, ok := args[key].(bool)
	return value, ok
}

func stringMap(value any) (models.FieldMapping, error) {
	if value == nil {
		return nil, nil
	}
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("field_mapping 必须是对象")
	}
	mapping := models.FieldMapping{}
	for key, item := range raw {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("字段映射 %s 的值必须是字符串", key)
		}
		mapping[key] = text
	}
	if len(mapping) == 0 {
		return nil, nil
	}
	return mapping, nil
}

func stringList(value any) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	raw, ok := value.([]any)
	if !ok {
		return nil, errors.New("ignored_fields 必须是字符串数组")
	}
	items := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			return nil, errors.New("ignored_fields 必须是字符串数组")
		}
		text = strings.TrimSpace(text)
		if text != "" {
			items = append(items, text)
		}
	}
	return items, nil
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339)
}

func formatTimePtr(value *time.Time) string {
	if value == nil {
		return ""
	}
	return formatTime(*value)
}

var dsnSecret = regexp.MustCompile(`:[^:@/\s]+@`)

func redactSecrets(message string) string {
	return dsnSecret.ReplaceAllString(message, ":***@")
}

func mcpDiffValue(value any) any {
	if text, ok := value.(string); ok {
		return clip(text, 500)
	}
	return value
}

func clip(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…(已截断)"
}
