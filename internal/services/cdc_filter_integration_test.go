package services

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/redgreat/mergewong/internal/config"
	"github.com/redgreat/mergewong/internal/database"
	"github.com/redgreat/mergewong/internal/models"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// 真实 MySQL 集成测试：通过 MW_TEST_MYSQL_DSN 启用，例如
//
//	MW_TEST_MYSQL_DSN="root:root@tcp(127.0.0.1:3306)/?charset=utf8mb4&parseTime=True&loc=Local"
//
// 未设置时全部跳过。测试会在该实例上创建/销毁 mw_itest_src、mw_itest_dst 两个专用库，
// 不要指向任何含有业务数据的实例。
const (
	itestSourceConn = "mw_itest_source"
	itestTargetConn = "mw_itest_target"
	itestSourceDB   = "mw_itest_src"
	itestTargetDB   = "mw_itest_dst"
)

func mysqlIntegrationAvailable(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("MW_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("MW_TEST_MYSQL_DSN 未设置，跳过 MySQL 集成测试")
	}
	return dsn
}

func parseITestDSN(t *testing.T, dsn string) *drivermysql.Config {
	t.Helper()
	cfg, err := drivermysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("MW_TEST_MYSQL_DSN 解析失败: %v", err)
	}
	return cfg
}

func itestDatabaseConfig(t *testing.T, cfg *drivermysql.Config, dbName string) config.DatabaseConfig {
	t.Helper()
	host, port := cfg.Addr, 3306
	if idx := strings.LastIndex(cfg.Addr, ":"); idx >= 0 {
		host = cfg.Addr[:idx]
		if p, err := strconv.Atoi(cfg.Addr[idx+1:]); err == nil {
			port = p
		}
	}
	charset := cfg.Params["charset"]
	if charset == "" {
		charset = "utf8mb4"
	}
	return config.DatabaseConfig{
		Type:     "mysql",
		Host:     host,
		Port:     port,
		Database: dbName,
		Username: cfg.User,
		Password: cfg.Passwd,
		Charset:  charset,
		MaxIdle:  2,
		MaxOpen:  5,
	}
}

// setupCDCFilterIntegration 建库建表并注册连接，返回源/目标两个 gorm 句柄。
// 每个子测试前用 reset 清数据。
func setupCDCFilterIntegration(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	dsn := mysqlIntegrationAvailable(t)
	cfg := parseITestDSN(t, dsn)

	// 用管理连接重建两个测试库，保证用例之间互不影响
	adminDSN := fmt.Sprintf("%s:%s@tcp(%s)/?charset=utf8mb4&parseTime=True&loc=Local&interpolateParams=true", cfg.User, cfg.Passwd, cfg.Addr)
	admin, err := gorm.Open(gormmysql.Open(adminDSN), &gorm.Config{})
	if err != nil {
		t.Fatalf("连接测试实例失败: %v", err)
	}
	for _, dbName := range []string{itestSourceDB, itestTargetDB} {
		if err := admin.Exec("DROP DATABASE IF EXISTS " + dbName).Error; err != nil {
			t.Fatalf("清理测试库失败: %v", err)
		}
		if err := admin.Exec("CREATE DATABASE " + dbName + " CHARACTER SET utf8mb4").Error; err != nil {
			t.Fatalf("创建测试库失败: %v", err)
		}
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}

	manager := database.GetManager()
	for _, item := range []struct {
		name   string
		dbName string
	}{
		{itestSourceConn, itestSourceDB},
		{itestTargetConn, itestTargetDB},
	} {
		_ = manager.RemoveConnection(item.name)
		if err := manager.AddConnection(item.name, itestDatabaseConfig(t, cfg, item.dbName)); err != nil {
			t.Fatalf("注册连接 %s 失败: %v", item.name, err)
		}
	}
	sourceDB, err := manager.GetConnection(itestSourceConn)
	if err != nil {
		t.Fatal(err)
	}
	targetDB, err := manager.GetConnection(itestTargetConn)
	if err != nil {
		t.Fatal(err)
	}

	ddl := `(id BIGINT PRIMARY KEY, tenant_id BIGINT NOT NULL, val VARCHAR(64), note VARCHAR(64), updated_at DATETIME NULL)`
	for _, stmt := range []struct {
		db   *gorm.DB
		sqls []string
	}{
		{sourceDB, []string{
			"CREATE TABLE items " + ddl,
		}},
		{targetDB, []string{
			"CREATE TABLE items " + ddl,
			"CREATE TABLE items_renamed (id BIGINT PRIMARY KEY, tenant_id BIGINT NOT NULL, val2 VARCHAR(64), note VARCHAR(64), updated_at DATETIME NULL)",
			"CREATE TABLE items_unfiltered " + ddl,
		}},
	} {
		for _, sql := range stmt.sqls {
			if err := stmt.db.Exec(sql).Error; err != nil {
				t.Fatalf("建表失败 %s: %v", sql, err)
			}
		}
	}
	t.Cleanup(func() {
		_ = manager.RemoveConnection(itestSourceConn)
		_ = manager.RemoveConnection(itestTargetConn)
	})
	return sourceDB, targetDB
}

func itestTask() *models.SyncTask {
	return &models.SyncTask{ID: 990001, SourceDB: itestSourceConn, TargetDB: itestTargetConn, SyncType: "full_cdc", SyncBatchSize: 100}
}

func itestMapping(targetTable, customWhere string) *models.SyncTaskTable {
	return &models.SyncTaskTable{
		ID:               990001,
		TaskID:           990001,
		SourceTable:      "items",
		TargetTable:      targetTable,
		SourcePrimaryKey: "id",
		TargetPrimaryKey: "id",
		CustomWhere:      customWhere,
		SyncState:        "active",
	}
}

func itestOp(kind string, mapping *models.SyncTaskTable, id int64, tenant int64, val string) cdcOperation {
	return cdcOperation{
		kind:    kind,
		mapping: mapping,
		columns: []string{"id", "tenant_id", "val", "note", "updated_at"},
		values:  []interface{}{id, tenant, val, nil, nil},
	}
}

func itestApply(t *testing.T, targetDB *gorm.DB, task *models.SyncTask, ops ...cdcOperation) {
	t.Helper()
	if err := applyCDCTransaction(targetDB, ops, task, nil, time.Now()); err != nil {
		t.Fatalf("applyCDCTransaction: %v", err)
	}
}

func itestTargetRows(t *testing.T, targetDB *gorm.DB, table string) map[string]map[string]interface{} {
	t.Helper()
	rows, err := scanRows(targetDB, "SELECT * FROM "+quoteMySQL(table))
	if err != nil {
		t.Fatalf("读取目标表失败: %v", err)
	}
	result := map[string]map[string]interface{}{}
	for _, row := range rows {
		result[valueString(row["id"])] = row
	}
	return result
}

func itestInsertSource(t *testing.T, sourceDB *gorm.DB, id, tenant int64, val string) {
	t.Helper()
	if err := sourceDB.Exec("INSERT INTO items (id, tenant_id, val) VALUES (?, ?, ?)", id, tenant, val).Error; err != nil {
		t.Fatalf("插入源数据失败: %v", err)
	}
}

func itestReset(t *testing.T, sourceDB, targetDB *gorm.DB) {
	t.Helper()
	for _, item := range []struct {
		db    *gorm.DB
		table string
	}{
		{sourceDB, "items"},
		{targetDB, "items"},
		{targetDB, "items_renamed"},
		{targetDB, "items_unfiltered"},
	} {
		if err := item.db.Exec("DELETE FROM " + item.table).Error; err != nil {
			t.Fatalf("清理数据失败: %v", err)
		}
	}
}

func TestCDCFilterIntegration(t *testing.T) {
	sourceDB, targetDB := setupCDCFilterIntegration(t)
	task := itestTask()
	filtered := itestMapping("items", "tenant_id = 1")

	t.Run("插入命中过滤条件的行进入目标", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		itestInsertSource(t, sourceDB, 1, 1, "hit")
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 1, 1, "hit"))
		rows := itestTargetRows(t, targetDB, "items")
		if len(rows) != 1 || rows["1"]["val"] != "hit" {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("插入不满足过滤条件的行不进入目标", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		itestInsertSource(t, sourceDB, 2, 2, "miss")
		// 事件里带着完整行值，但回源确认时该行不满足过滤条件，必须被丢弃
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 2, 2, "miss"))
		if rows := itestTargetRows(t, targetDB, "items"); len(rows) != 0 {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("更新移出过滤范围后目标行被删除", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		itestInsertSource(t, sourceDB, 3, 1, "in")
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 3, 1, "in"))
		if rows := itestTargetRows(t, targetDB, "items"); len(rows) != 1 {
			t.Fatalf("前置 rows=%v", rows)
		}
		// 源端把 tenant_id 改成 2（移出范围），事件是 update 的 after-image
		if err := sourceDB.Exec("UPDATE items SET tenant_id = 2 WHERE id = 3").Error; err != nil {
			t.Fatal(err)
		}
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 3, 2, "in"))
		if rows := itestTargetRows(t, targetDB, "items"); len(rows) != 0 {
			t.Fatalf("移出范围后行仍存在: %v", rows)
		}
	})

	t.Run("更新移入过滤范围后行进入目标", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		itestInsertSource(t, sourceDB, 4, 2, "out")
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 4, 2, "out"))
		if rows := itestTargetRows(t, targetDB, "items"); len(rows) != 0 {
			t.Fatalf("前置 rows=%v", rows)
		}
		if err := sourceDB.Exec("UPDATE items SET tenant_id = 1, val = 'moved-in' WHERE id = 4").Error; err != nil {
			t.Fatal(err)
		}
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 4, 1, "moved-in"))
		rows := itestTargetRows(t, targetDB, "items")
		if len(rows) != 1 || rows["4"]["val"] != "moved-in" {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("源端删除后目标行被删除", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		itestInsertSource(t, sourceDB, 5, 1, "gone")
		itestApply(t, targetDB, task, itestOp("upsert", filtered, 5, 1, "gone"))
		if err := sourceDB.Exec("DELETE FROM items WHERE id = 5").Error; err != nil {
			t.Fatal(err)
		}
		itestApply(t, targetDB, task, itestOp("delete", filtered, 5, 1, "gone"))
		if rows := itestTargetRows(t, targetDB, "items"); len(rows) != 0 {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("同事务 delete 后 insert 以最终状态为准", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		itestInsertSource(t, sourceDB, 6, 1, "final")
		// REPLACE INTO 场景：先生成 delete 再生成 insert，压缩后必须以 upsert 收尾
		itestApply(t, targetDB, task, itestOp("delete", filtered, 6, 1, "old"), itestOp("upsert", filtered, 6, 1, "final"))
		rows := itestTargetRows(t, targetDB, "items")
		if len(rows) != 1 || rows["6"]["val"] != "final" {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("字段改名场景回源写入映射列", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		renamed := itestMapping("items_renamed", "tenant_id = 1")
		renamed.FieldMapping = models.FieldMapping{"val": "val2"}
		itestInsertSource(t, sourceDB, 8, 1, "renamed-val")
		itestApply(t, targetDB, task, itestOp("upsert", renamed, 8, 1, "renamed-val"))
		rows := itestTargetRows(t, targetDB, "items_renamed")
		if len(rows) != 1 || rows["8"]["val2"] != "renamed-val" {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("无过滤条件的表不回源直接使用事件值", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		unfiltered := itestMapping("items_unfiltered", "")
		// 源端根本没有 id=9 这一行；非过滤表必须直接信任事件值，证明没走回源确认
		itestApply(t, targetDB, task, itestOp("upsert", unfiltered, 9, 2, "event-value"))
		rows := itestTargetRows(t, targetDB, "items_unfiltered")
		if len(rows) != 1 || rows["9"]["val"] != "event-value" {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("无过滤条件的表删除事件按主键删除", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		unfiltered := itestMapping("items_unfiltered", "")
		itestApply(t, targetDB, task, itestOp("upsert", unfiltered, 10, 2, "x"))
		itestApply(t, targetDB, task, itestOp("delete", unfiltered, 10, 2, "x"))
		if rows := itestTargetRows(t, targetDB, "items_unfiltered"); len(rows) != 0 {
			t.Fatalf("rows=%v", rows)
		}
	})

	t.Run("非法过滤条件给出明确错误", func(t *testing.T) {
		itestReset(t, sourceDB, targetDB)
		broken := itestMapping("items", "no_such_column = 1")
		itestInsertSource(t, sourceDB, 11, 1, "x")
		err := applyCDCTransaction(targetDB, []cdcOperation{itestOp("upsert", broken, 11, 1, "x")}, task, nil, time.Now())
		if err == nil || !strings.Contains(err.Error(), "回源确认失败") {
			t.Fatalf("应明确失败, err=%v", err)
		}
	})
}
