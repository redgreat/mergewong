package services

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/redgreat/mergewong/internal/database"
	"github.com/redgreat/mergewong/internal/models"
	"gorm.io/gorm"
)

type PrecheckItem struct {
	Level      string `json:"level"`
	Object     string `json:"object"`
	Message    string `json:"message"`
	Code       string `json:"code,omitempty"`
	ConfirmKey string `json:"confirm_key,omitempty"`
}

type PrecheckResult struct {
	Passed bool           `json:"passed"`
	Items  []PrecheckItem `json:"items"`
}

type mysqlColumn struct {
	Field string `gorm:"column:Field"`
	Type  string `gorm:"column:Type"`
	Key   string `gorm:"column:Key"`
}

func (s *SyncService) PrecheckTask(taskID uint) (*PrecheckResult, error) {
	task, err := s.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	result := &PrecheckResult{Passed: true}
	add := func(level, object, message string) {
		result.Items = append(result.Items, PrecheckItem{Level: level, Object: object, Message: message})
		if level == "error" {
			result.Passed = false
		}
	}
	addConfirmable := func(level, object, message, code, confirmKey string) {
		result.Items = append(result.Items, PrecheckItem{Level: level, Object: object, Message: message, Code: code, ConfirmKey: confirmKey})
		if level == "error" {
			result.Passed = false
		}
	}

	var sourceConn, targetConn models.DatabaseConnection
	if err := s.systemDB.Where("name = ?", task.SourceDB).First(&sourceConn).Error; err != nil {
		return nil, err
	}
	if err := s.systemDB.Where("name = ?", task.TargetDB).First(&targetConn).Error; err != nil {
		return nil, err
	}
	if sourceConn.Type != "mysql" || targetConn.Type != "mysql" {
		add("error", "连接类型", "可靠多表同步当前仅支持 MySQL → MySQL")
		return result, nil
	}
	if task.SyncType == "cdc" || task.SyncType == "full_cdc" {
		if task.ScheduleType != "manual" {
			add("error", "执行方式", "Binlog CDC 由任务自身持续运行，不需要 Cron 或轮询间隔")
		}
	}
	sourceDB, err := database.GetManager().GetConnection(task.SourceDB)
	if err != nil {
		add("error", "源连接", err.Error())
		return result, nil
	}
	targetDB, err := database.GetManager().GetConnection(task.TargetDB)
	if err != nil {
		add("error", "目标连接", err.Error())
		return result, nil
	}
	if sqlDB, err := sourceDB.DB(); err != nil || sqlDB.Ping() != nil {
		add("error", "源连接", "源数据库不可连接")
	} else {
		add("success", "源连接", "连接正常")
	}
	if sqlDB, err := targetDB.DB(); err != nil || sqlDB.Ping() != nil {
		add("error", "目标连接", "目标数据库不可连接")
	} else {
		add("success", "目标连接", "连接正常")
	}
	grants, grantErr := mysqlCurrentGrants(targetDB)
	if grantErr != nil {
		add("warning", "目标权限", "无法读取账号授权信息: "+grantErr.Error())
	}
	if task.SyncType == "cdc" || task.SyncType == "full_cdc" {
		var variable struct {
			VariableName string `gorm:"column:Variable_name"`
			Value        string `gorm:"column:Value"`
		}
		if err := sourceDB.Raw("SHOW VARIABLES LIKE 'log_bin'").Scan(&variable).Error; err != nil || strings.ToUpper(variable.Value) != "ON" {
			add("error", "Binlog", "源库必须开启 log_bin")
		} else {
			add("success", "Binlog", "log_bin 已开启")
		}
		variable = struct {
			VariableName string `gorm:"column:Variable_name"`
			Value        string `gorm:"column:Value"`
		}{}
		_ = sourceDB.Raw("SHOW VARIABLES LIKE 'binlog_format'").Scan(&variable).Error
		if strings.ToUpper(variable.Value) != "ROW" {
			add("error", "Binlog 格式", "binlog_format 必须为 ROW")
		} else {
			add("success", "Binlog 格式", "ROW 模式")
		}
		variable = struct {
			VariableName string `gorm:"column:Variable_name"`
			Value        string `gorm:"column:Value"`
		}{}
		_ = sourceDB.Raw("SHOW VARIABLES LIKE 'binlog_row_image'").Scan(&variable).Error
		if strings.ToUpper(variable.Value) != "FULL" {
			add("error", "行镜像", "binlog_row_image 必须为 FULL，才能可靠处理更新和删除")
		} else {
			add("success", "行镜像", "FULL 模式")
		}
		sourceGrants, err := mysqlCurrentGrants(sourceDB)
		upper := strings.ToUpper(sourceGrants)
		if err != nil || (!strings.Contains(upper, "ALL PRIVILEGES") && (!strings.Contains(upper, "REPLICATION SLAVE") || !strings.Contains(upper, "REPLICATION CLIENT"))) {
			add("error", "源端权限", "CDC 账号需要 REPLICATION SLAVE 和 REPLICATION CLIENT 权限")
		}
		if _, _, err := currentMySQLPosition(task.SourceDB); err != nil {
			add("error", "Binlog 位点", err.Error())
		} else {
			add("success", "Binlog 位点", "可读取当前位点")
		}
	}
	if grantErr == nil {
		if !mysqlGrantAllows(grants, "INSERT") {
			add("error", "目标权限", "目标账号缺少 INSERT 权限")
		} else {
			add("success", "目标权限", "目标账号具备写入权限")
		}
	}

	needsCreate := false
	if len(task.TaskTables) == 0 {
		task.TaskTables = []models.SyncTaskTable{{TaskID: task.ID, SourceTable: task.SourceTable, TargetTable: task.TargetTable, IncrementalKey: task.IncrementalKey, FieldMapping: task.FieldMapping}}
	}
	for i := range task.TaskTables {
		mapping := &task.TaskTables[i]
		object := mapping.SourceTable + " → " + mapping.TargetTable
		if !validMySQLIdentifier(mapping.SourceTable) || !validMySQLIdentifier(mapping.TargetTable) {
			add("error", object, "表名只能包含字母、数字、下划线和 $，且不能以数字开头")
			continue
		}
		sourceColumns, err := describeMySQLTable(sourceDB, mapping.SourceTable)
		if err != nil {
			add("error", object, "读取源表结构失败: "+err.Error())
			continue
		}
		// 上一次预检查冻结的字段白名单。本轮以其为基线区分"新增字段"与"同步中字段"，
		// 只有整次预检查通过后才落库新的白名单。日常同步始终使用落库的白名单，
		// 源表后续新增字段不会自动进入现有任务。
		previousFrozen := append(models.StringList{}, mapping.SourceColumns...)
		liveColumnNames := mysqlColumnFieldNames(sourceColumns)
		permissionRows, permissionErr := sourceDB.Raw("SELECT * FROM `" + mapping.SourceTable + "` LIMIT 0").Rows()
		if permissionErr != nil {
			add("error", object, "源账号缺少读取权限: "+permissionErr.Error())
			continue
		}
		permissionRows.Close()
		// 过滤条件会进入全量、补数和 CDC 回源确认的 SQL，必须在这里提前验证，
		// 否则非法条件要到同步或 CDC 运行时才暴露，且会让 CDC 反复失败停止
		if strings.TrimSpace(mapping.CustomWhere) != "" {
			filterRows, filterErr := sourceDB.Raw("SELECT 1 FROM `" + mapping.SourceTable + "` WHERE (" + mapping.CustomWhere + ") LIMIT 0").Rows()
			if filterErr != nil {
				add("error", object, "过滤条件不是合法 SQL 或引用了不存在的字段: "+filterErr.Error())
				continue
			}
			filterRows.Close()
			add("success", object, "过滤条件校验通过")
		}
		pk := primaryKeyOf(sourceColumns)
		if pk == "" {
			add("error", object, "源表没有单列主键，无法稳定分页和幂等写入")
			continue
		}
		for sourceName := range mapping.FieldMapping {
			if ignoredField(mapping, sourceName) {
				add("error", object, "忽略字段不能再配置字段映射: "+sourceName)
				continue
			}
			if !hasColumn(sourceColumns, sourceName) {
				add("error", object, "字段映射的源字段不存在: "+sourceName)
			}
		}
		mappedTargets := map[string]string{}
		for _, column := range sourceColumns {
			if ignoredField(mapping, column.Field) {
				continue
			}
			targetName := mappedColumn(mapping.FieldMapping, column.Field)
			if previous, ok := mappedTargets[targetName]; ok && previous != column.Field {
				add("error", object, fmt.Sprintf("字段映射目标重复: %s 和 %s 都写入 %s", previous, column.Field, targetName))
			}
			mappedTargets[targetName] = column.Field
		}
		if ignoredField(mapping, pk) {
			add("error", object, "主键字段不能忽略: "+pk)
			continue
		}
		mapping.SourcePrimaryKey, mapping.TargetPrimaryKey = pk, mappedColumn(mapping.FieldMapping, pk)
		if targetDB.Migrator().HasTable(mapping.TargetTable) {
			targetColumns, err := describeMySQLTable(targetDB, mapping.TargetTable)
			if err != nil {
				add("error", object, "读取目标表结构失败: "+err.Error())
				continue
			}
			if primaryKeyOf(targetColumns) != mapping.TargetPrimaryKey {
				add("error", object, "目标表必须使用单列主键: "+mapping.TargetPrimaryKey)
				continue
			}
			triggers, triggerErr := mysqlTriggerNames(targetDB, mapping.TargetTable)
			if triggerErr == nil && len(triggers) > 0 {
				add("warning", object, "目标表存在触发器: "+strings.Join(triggers, "、")+"；若触发器内部 INSERT 未指定列清单，可能导致 Column count doesn't match value count")
			}
			targetColumnSet := map[string]bool{}
			for _, targetColumn := range targetColumns {
				targetColumnSet[targetColumn.Field] = true
			}
			plan := planColumnSync(liveColumnNames, targetColumnSet, previousFrozen, mapping)
			missingSet := map[string]bool{}
			for _, column := range plan.NewMissingTarget {
				missingSet[column] = true
				add("warning", object, "源表新增字段 "+column+" 目标表缺失，本轮不同步该字段；如需同步请先给目标表加列再重新预检查")
			}
			for _, column := range plan.FrozenMissingTarget {
				missingSet[column] = true
				add("error", object, "目标表缺少字段: "+mappedColumn(mapping.FieldMapping, column)+"（该字段在现有同步范围内，链路已断裂，请给目标表补列或将该字段加入忽略列表）")
			}
			for _, column := range plan.DroppedSource {
				add("warning", object, "源表已删除字段 "+column+"，本次预检查通过后将从同步范围移除")
			}
			for _, column := range sourceColumns {
				if ignoredField(mapping, column.Field) || missingSet[column.Field] {
					continue
				}
				targetName := mappedColumn(mapping.FieldMapping, column.Field)
				targetColumn, ok := findColumn(targetColumns, targetName)
				if !ok {
					continue
				}
				if mysqlBaseType(column.Type) != mysqlBaseType(targetColumn.Type) {
					confirmKey := typeMismatchKey(column.Field, targetName)
					message := fmt.Sprintf("字段类型不兼容: %s(%s) → %s(%s)", column.Field, column.Type, targetName, targetColumn.Type)
					if confirmedTypeMismatch(mapping, confirmKey) {
						addConfirmable("warning", object, "已确认忽略"+message, "type_mismatch", confirmKey)
					} else {
						addConfirmable("error", object, message, "type_mismatch", confirmKey)
					}
				}
			}
			mapping.SourceColumns = plan.Whitelist
			syncable := 0
			for _, column := range plan.Whitelist {
				if !ignoredField(mapping, column) && !missingSet[column] {
					syncable++
				}
			}
			if syncable == 0 {
				add("error", object, "目标表与源表没有任何可同步字段，请检查是否配错目标表")
			} else {
				add("success", object, "源表、目标表和主键检查通过")
			}
		} else {
			needsCreate = true
			// 目标表将按源表结构创建，全部现有字段都可同步
			mapping.SourceColumns = liveColumnNames
			if len(mapping.FieldMapping) > 0 {
				add("error", object, "目标表不存在时不能使用字段改名，请先创建目标表")
			} else {
				add("warning", object, "目标表不存在，首次执行时将按源表结构创建")
			}
		}
	}
	if needsCreate && grantErr == nil && !mysqlGrantAllows(grants, "CREATE") {
		add("error", "目标权限", "存在待创建目标表，但目标账号缺少 CREATE 权限")
	}

	if result.Passed {
		err = s.systemDB.Transaction(func(tx *gorm.DB) error {
			for i := range task.TaskTables {
				m := &task.TaskTables[i]
				if m.ID == 0 {
					m.TaskID, m.Position = task.ID, i
					if err := tx.Create(m).Error; err != nil {
						return err
					}
				} else if err := tx.Model(&models.SyncTaskTable{}).Where("id = ?", m.ID).Updates(map[string]interface{}{"source_primary_key": m.SourcePrimaryKey, "target_primary_key": m.TargetPrimaryKey, "source_columns": m.SourceColumns, "ignored_fields": m.IgnoredFields, "type_mismatch_ignores": m.TypeMismatchIgnores}).Error; err != nil {
					return err
				}
			}
			// 预检查通过只更新验证状态，不覆盖 runtime_status 也不修改启用状态。
			// status 是用户语义上的启用开关：预检查通过不应该悄悄拉起被用户禁用的任务，
			// 保持原有的 paused/stopped/failed/completed 状态，由用户手动决定是否启动。
			// 新建任务（status=0 且从未验证通过）仍需通过预检查后手动启用。
			updates := map[string]interface{}{"validation_status": "passed"}
			if task.Status == 0 && (task.ValidationStatus == "pending" || task.ValidationStatus == "failed") {
				// 新任务首次验证通过，或此前因验证失败被禁用的任务修复后，自动恢复启用；
				// validation=passed 后被用户手动禁用的任务不受影响。
				updates["status"] = 1
			}
			return tx.Model(&models.SyncTask{}).Where("id = ?", task.ID).Updates(updates).Error
		})
		if err != nil {
			return nil, err
		}
	} else {
		// 预检查失败只记录验证结果，不再自动禁用任务：
		// 已冻结字段白名单的任务仍可按既有同步范围继续运行，
		// schema 演进（源表加列）不应该打断生产同步链路。
		_ = s.systemDB.Model(&models.SyncTask{}).Where("id = ?", task.ID).Updates(map[string]interface{}{"validation_status": "failed"}).Error
	}
	return result, nil
}

// columnSyncPlan 是预检查对单张表字段同步范围的规划结果。
// 核心原则：源表 schema 演进（加列/删列/改类型）不能打断已有同步链路。
type columnSyncPlan struct {
	// Whitelist 是本次预检查通过后应冻结的源表字段白名单。
	// = 源表现有字段 - 目标表缺失的新增字段。删除的源字段自然消失。
	Whitelist models.StringList
	// NewMissingTarget 是源表新增（不在旧白名单）且目标表缺失的字段。
	// 这些字段本轮不进白名单，只警告；给目标表加列后重新预检查才会纳入。
	NewMissingTarget []string
	// FrozenMissingTarget 是旧白名单中正在同步、但目标表缺失的字段。
	// 这是真正的链路断裂，必须报错。
	FrozenMissingTarget []string
	// DroppedSource 是旧白名单中、源表已删除的字段。仅提示。
	DroppedSource []string
}

// planColumnSync 计算单表冻结白名单与字段级问题分类，是纯函数便于测试。
// liveColumns 为源表现有字段（有序），targetColumns 为目标表现有字段名集合，
// previousFrozen 为上一次预检查冻结的白名单（可为空）。
func planColumnSync(liveColumns []string, targetColumns map[string]bool, previousFrozen models.StringList, mapping *models.SyncTaskTable) columnSyncPlan {
	plan := columnSyncPlan{Whitelist: models.StringList{}}
	frozen := map[string]bool{}
	for _, column := range previousFrozen {
		frozen[column] = true
	}
	live := map[string]bool{}
	for _, column := range liveColumns {
		live[column] = true
	}
	for _, column := range previousFrozen {
		if !live[column] && !ignoredField(mapping, column) {
			plan.DroppedSource = append(plan.DroppedSource, column)
		}
	}
	for _, column := range liveColumns {
		if ignoredField(mapping, column) {
			// 忽略字段不进同步范围，但保留在白名单中以便取消忽略时恢复
			plan.Whitelist = append(plan.Whitelist, column)
			continue
		}
		targetName := mappedColumn(mapping.FieldMapping, column)
		if targetColumns[targetName] {
			plan.Whitelist = append(plan.Whitelist, column)
			continue
		}
		if frozen[column] {
			plan.FrozenMissingTarget = append(plan.FrozenMissingTarget, column)
			// 仍在白名单中保留位置，等目标表补列后无需重新预检查即可恢复
			plan.Whitelist = append(plan.Whitelist, column)
		} else {
			plan.NewMissingTarget = append(plan.NewMissingTarget, column)
		}
	}
	return plan
}

var mysqlIdentifierPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

func validMySQLIdentifier(value string) bool { return mysqlIdentifierPattern.MatchString(value) }

func describeMySQLTable(db *gorm.DB, table string) ([]mysqlColumn, error) {
	if !taskIdentifierPattern.MatchString(table) {
		return nil, fmt.Errorf("非法表名")
	}
	var columns []mysqlColumn
	if err := db.Raw("DESCRIBE `" + table + "`").Scan(&columns).Error; err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("表不存在")
	}
	return columns, nil
}

func mysqlColumnFieldNames(columns []mysqlColumn) models.StringList {
	names := make(models.StringList, 0, len(columns))
	for _, column := range columns {
		names = append(names, column.Field)
	}
	return names
}

func primaryKeyOf(columns []mysqlColumn) string {
	keys := []string{}
	for _, column := range columns {
		if strings.EqualFold(column.Key, "PRI") {
			keys = append(keys, column.Field)
		}
	}
	if len(keys) == 1 {
		return keys[0]
	}
	return ""
}

func hasColumn(columns []mysqlColumn, name string) bool {
	for _, column := range columns {
		if column.Field == name {
			return true
		}
	}
	return false
}

func findColumn(columns []mysqlColumn, name string) (mysqlColumn, bool) {
	for _, column := range columns {
		if column.Field == name {
			return column, true
		}
	}
	return mysqlColumn{}, false
}

func mysqlBaseType(value string) string {
	value = strings.ToLower(value)
	if index := strings.Index(value, "("); index >= 0 {
		value = value[:index]
	}
	return strings.TrimSpace(strings.TrimSuffix(value, " unsigned"))
}

func mappedColumn(mapping models.FieldMapping, source string) string {
	if target, ok := mapping[source]; ok && target != "" {
		return target
	}
	return source
}

func ignoredField(mapping *models.SyncTaskTable, source string) bool {
	for _, field := range mapping.IgnoredFields {
		if field == source {
			return true
		}
	}
	return false
}

func typeMismatchKey(source, target string) string {
	return source + "->" + target
}

func confirmedTypeMismatch(mapping *models.SyncTaskTable, key string) bool {
	for _, confirmed := range mapping.TypeMismatchIgnores {
		if confirmed == key {
			return true
		}
	}
	return false
}

var mysqlAllGrantPattern = regexp.MustCompile(`\bALL\b`)

// mysqlGrantAllows 判断授权语句是否包含指定权限，兼容 ADB 用 ALL 表示全部权限
func mysqlGrantAllows(grants, privilege string) bool {
	upper := strings.ToUpper(grants)
	if mysqlAllGrantPattern.MatchString(upper) {
		return true
	}
	return strings.Contains(upper, strings.ToUpper(privilege))
}

func mysqlCurrentGrants(db *gorm.DB) (string, error) {
	rows, err := db.Raw("SHOW GRANTS").Rows()
	if err != nil {
		return "", err
	}
	defer rows.Close()
	grants := []string{}
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return "", err
		}
		grants = append(grants, grant)
	}
	return strings.Join(grants, "\n"), rows.Err()
}

func mysqlTriggerNames(db *gorm.DB, table string) ([]string, error) {
	if !taskIdentifierPattern.MatchString(table) {
		return nil, fmt.Errorf("非法表名")
	}
	rows, err := db.Raw("SHOW TRIGGERS WHERE `Table` = ?", table).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	triggerIndex := -1
	for i, column := range columns {
		if strings.EqualFold(column, "Trigger") {
			triggerIndex = i
			break
		}
	}
	if triggerIndex < 0 {
		return nil, nil
	}
	triggers := []string{}
	for rows.Next() {
		values := make([]interface{}, len(columns))
		pointers := make([]interface{}, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		triggers = append(triggers, valueString(values[triggerIndex]))
	}
	return triggers, rows.Err()
}
