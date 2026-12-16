package services

import (
	"fmt"
	"strings"
	"testing"

	"github.com/redgreat/mergewong/internal/database"
	"github.com/redgreat/mergewong/internal/models"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// ResetTask 集成测试：复用 MW_TEST_MYSQL_DSN，在专用库 mw_itest_sys 里
// 验证重置后的状态清理与类型/状态门禁。系统库连接全局唯一，
// 用例间通过串行执行与独立任务 ID 隔离。

const itestSystemDB = "mw_itest_sys"

func setupResetIntegration(t *testing.T) *SyncService {
	t.Helper()
	dsn := mysqlIntegrationAvailable(t)
	cfg := parseITestDSN(t, dsn)
	adminDSN := fmt.Sprintf("%s:%s@tcp(%s)/?charset=utf8mb4&parseTime=True&loc=Local&interpolateParams=true", cfg.User, cfg.Passwd, cfg.Addr)
	admin, err := gorm.Open(gormmysql.Open(adminDSN), &gorm.Config{})
	if err != nil {
		t.Fatalf("连接测试实例失败: %v", err)
	}
	if err := admin.Exec("DROP DATABASE IF EXISTS " + itestSystemDB).Error; err != nil {
		t.Fatalf("清理系统测试库失败: %v", err)
	}
	if err := admin.Exec("CREATE DATABASE " + itestSystemDB + " CHARACTER SET utf8mb4").Error; err != nil {
		t.Fatalf("创建系统测试库失败: %v", err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}

	manager := database.GetManager()
	_ = manager.RemoveConnection("system")
	if err := manager.AddConnection("system", itestDatabaseConfig(t, cfg, itestSystemDB)); err != nil {
		t.Fatalf("注册系统连接失败: %v", err)
	}
	sysDB, err := manager.GetConnection("system")
	if err != nil {
		t.Fatal(err)
	}
	if err := sysDB.AutoMigrate(
		&models.SyncTask{}, &models.SyncTaskTable{}, &models.SyncCheckpoint{},
		&models.SyncSnapshotShardCheckpoint{}, &models.SyncCDCCheckpoint{},
		&models.SyncXAPreparedTransaction{}, &models.SyncLog{},
	); err != nil {
		t.Fatalf("系统库迁移失败: %v", err)
	}
	t.Cleanup(func() { _ = manager.RemoveConnection("system") })
	return NewSyncService()
}

func seedResetTask(t *testing.T, svc *SyncService, syncType, runtimeStatus string) *models.SyncTask {
	t.Helper()
	task := &models.SyncTask{
		Name: "重置测试-" + syncType, SourceDB: "src", TargetDB: "dst",
		SyncType: syncType, Status: 1, ValidationStatus: "passed",
		RuntimeStatus: runtimeStatus, SyncBatchSize: 100,
	}
	if err := svc.systemDB.Create(task).Error; err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	table := models.SyncTaskTable{
		TaskID: task.ID, SourceTable: "items", TargetTable: "items",
		SyncState: "active", ProgressPercent: 100, SnapshotTotal: 500, SnapshotProcessed: 500,
	}
	if err := svc.systemDB.Create(&table).Error; err != nil {
		t.Fatalf("建任务表失败: %v", err)
	}
	for _, model := range []interface{}{
		&models.SyncCheckpoint{TaskTableID: table.ID, Completed: true},
		&models.SyncSnapshotShardCheckpoint{TaskTableID: table.ID, ShardIndex: 0, Completed: true, ProcessedRows: 500},
	} {
		if err := svc.systemDB.Create(model).Error; err != nil {
			t.Fatalf("建快照断点失败: %v", err)
		}
	}
	return task
}

func TestResetTaskRejectsUnsupportedTypes(t *testing.T) {
	svc := setupResetIntegration(t)
	task := seedResetTask(t, svc, "cdc", "paused")
	if err := svc.ResetTask(task.ID); err == nil || !strings.Contains(err.Error(), "支持重置") {
		t.Fatalf("纯 CDC 任务应拒绝重置, err=%v", err)
	}
}

func TestResetTaskRejectsRunning(t *testing.T) {
	svc := setupResetIntegration(t)
	for _, state := range []string{"initializing", "catching_up", "cdc_running"} {
		task := seedResetTask(t, svc, "full_cdc", state)
		if err := svc.ResetTask(task.ID); err == nil || !strings.Contains(err.Error(), "请先暂停") {
			t.Fatalf("%s 状态应拒绝重置, err=%v", state, err)
		}
	}
}

func TestResetTaskFullCDCCleansState(t *testing.T) {
	svc := setupResetIntegration(t)
	task := seedResetTask(t, svc, "full_cdc", "paused")
	if err := svc.systemDB.Create(&models.SyncCDCCheckpoint{TaskID: task.ID, BinlogFile: "mysql-bin.000001", BinlogPosition: 4, SnapshotCompleted: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.systemDB.Create(&models.SyncXAPreparedTransaction{TaskID: task.ID, XIDKey: "xa-1", BinlogFile: "mysql-bin.000001", BinlogPosition: 100}).Error; err != nil {
		t.Fatal(err)
	}

	if err := svc.ResetTask(task.ID); err != nil {
		t.Fatalf("暂停的 full_cdc 任务应可重置: %v", err)
	}

	var cdcCount, xaCount, cpCount, shardCount int64
	svc.systemDB.Model(&models.SyncCDCCheckpoint{}).Where("task_id = ?", task.ID).Count(&cdcCount)
	svc.systemDB.Model(&models.SyncXAPreparedTransaction{}).Where("task_id = ?", task.ID).Count(&xaCount)
	svc.systemDB.Model(&models.SyncCheckpoint{}).Where("task_table_id IN (SELECT id FROM sync_task_tables WHERE task_id = ?)", task.ID).Count(&cpCount)
	svc.systemDB.Model(&models.SyncSnapshotShardCheckpoint{}).Where("task_table_id IN (SELECT id FROM sync_task_tables WHERE task_id = ?)", task.ID).Count(&shardCount)
	if cdcCount != 0 {
		t.Fatal("重置后 CDC 检查点应删除，下次启动才能重新捕获位点")
	}
	if xaCount != 0 {
		t.Fatal("重置后 XA 残留应清除")
	}
	if cpCount != 0 || shardCount != 0 {
		t.Fatalf("重置后全量断点应清空 cp=%d shard=%d", cpCount, shardCount)
	}
	var table models.SyncTaskTable
	if err := svc.systemDB.Where("task_id = ?", task.ID).First(&table).Error; err != nil {
		t.Fatal(err)
	}
	if table.SyncState != "pending" || table.ProgressPercent != 0 || table.SnapshotProcessed != 0 {
		t.Fatalf("表状态应回到待初始化: state=%s percent=%v processed=%v", table.SyncState, table.ProgressPercent, table.SnapshotProcessed)
	}
	var logCount int64
	svc.systemDB.Model(&models.SyncLog{}).Where("task_id = ? AND event_type = ?", task.ID, "task_reset").Count(&logCount)
	if logCount != 1 {
		t.Fatalf("应记录一条重置事件, got %d", logCount)
	}
}

func TestResetTaskFullKeepsWorking(t *testing.T) {
	svc := setupResetIntegration(t)
	task := seedResetTask(t, svc, "full", "stopped")
	if err := svc.ResetTask(task.ID); err != nil {
		t.Fatalf("全量任务重置应可用: %v", err)
	}
	var cpCount int64
	svc.systemDB.Model(&models.SyncCheckpoint{}).Where("task_table_id IN (SELECT id FROM sync_task_tables WHERE task_id = ?)", task.ID).Count(&cpCount)
	if cpCount != 0 {
		t.Fatal("全量任务重置后断点应清空")
	}
}
