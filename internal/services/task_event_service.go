package services

import (
	"fmt"
	"sync"
	"time"

	"github.com/redgreat/mergewong/internal/models"
	"gorm.io/gorm"
)

func (s *SyncService) RecordTaskEvent(task *models.SyncTask, eventType, phase, status, message, detail string, rows, duration int64) {
	if task == nil {
		return
	}
	_ = s.systemDB.Create(&models.SyncLog{
		TaskID: task.ID, TaskName: task.Name, EventType: eventType, Phase: phase,
		Status: status, Message: message, Detail: detail, ErrorDetail: func() string {
			if status == "failed" {
				return detail
			}
			return ""
		}(),
		RowsAffected: rows, Duration: duration, CreatedAt: time.Now(),
	}).Error
}

func runtimeLabel(status string) string {
	switch status {
	case "initializing":
		return "全量初始化"
	case "catching_up":
		return "增量追数"
	case "cdc_running":
		return "增量同步中"
	case "paused":
		return "暂停"
	case "completed":
		return "完成"
	case "failed":
		return "失败"
	case "pending":
		return "待预检查"
	default:
		return "停止"
	}
}

var pauseUpdaters sync.Map

func (s *SyncService) PauseTask(taskID uint) error {
	task, err := s.GetTask(taskID)
	if err != nil {
		return err
	}
	if task.RuntimeStatus == "paused" {
		return nil
	}
	GetCDCManager().StopTask(taskID)
	now := time.Now()
	delaySeconds := task.DelaySeconds
	if delaySeconds <= 0 {
		if task.LastSuccessAt != nil {
			delaySeconds = int64(now.Sub(*task.LastSuccessAt).Seconds())
		}
	}
	if err := s.UpdateTask(taskID, map[string]interface{}{
		"runtime_status":   "paused",
		"last_run_status":  "paused",
		"last_run_message": "任务已暂停",
		"delay_seconds":    delaySeconds,
	}); err != nil {
		return err
	}
	_ = NewAlertService().ResolveTaskAlertSilent(taskID, "delay")
	s.RecordTaskEvent(task, "task_paused", "control", "success", "任务已暂停", "", 0, 0)
	// 同一任务只启动一个 updater
	if _, loaded := pauseUpdaters.LoadOrStore(taskID, true); !loaded {
		go s.pauseDelayUpdater(taskID)
	}
	return nil
}

func (s *SyncService) pauseDelayUpdater(taskID uint) {
	defer pauseUpdaters.Delete(taskID)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		var task models.SyncTask
		if err := s.systemDB.Select("id, runtime_status, delay_seconds, last_success_at").First(&task, taskID).Error; err != nil {
			return
		}
		if task.RuntimeStatus != "paused" {
			return
		}
		now := time.Now()
		if task.LastSuccessAt != nil {
			newDelay := int64(now.Sub(*task.LastSuccessAt).Seconds())
			_ = s.systemDB.Model(&task).Update("delay_seconds", newDelay)
		} else {
			_ = s.systemDB.Model(&task).Update("delay_seconds", gorm.Expr("delay_seconds + 30"))
		}
	}
}

func (s *SyncService) ResumeTask(taskID uint) error {
	task, err := s.GetTask(taskID)
	if err != nil {
		return err
	}
	if task.RuntimeStatus != "paused" && task.RuntimeStatus != "stopped" && task.RuntimeStatus != "failed" && task.RuntimeStatus != "completed" {
		return fmt.Errorf("当前状态不能开始任务")
	}
	if task.ValidationStatus != "passed" {
		return fmt.Errorf("任务预检查尚未通过")
	}
	if task.RepairStatus == "repairing" {
		return fmt.Errorf("数据修复写入中，不能启动同步")
	}
	s.RecordTaskEvent(task, "task_resumed", "control", "success", "任务开始运行", "", 0, 0)
	return s.ExecuteTask(taskID)
}

// ResetTask 重置同步任务：清除全量检查点后从头执行。
// 全量+CDC 任务会一并删除 Binlog 检查点，下次启动时重新捕获当前位点，
// 先全量初始化再从该位点消费增量；纯 CDC 任务没有全量语义，不支持重置。
func (s *SyncService) ResetTask(taskID uint) error {
	task, err := s.GetTask(taskID)
	if err != nil {
		return err
	}
	if task.SyncType != "full" && task.SyncType != "full_cdc" {
		return fmt.Errorf("只有全量同步或全量+CDC 任务支持重置")
	}
	if task.RuntimeStatus == "initializing" || task.RuntimeStatus == "catching_up" || task.RuntimeStatus == "cdc_running" {
		return fmt.Errorf("任务运行中不能重置，请先暂停")
	}
	if task.RepairStatus == "repairing" {
		return fmt.Errorf("数据修复写入中，不能重置任务")
	}
	repairTaskStateMu.Lock()
	defer repairTaskStateMu.Unlock()
	var current models.SyncTask
	if err := s.systemDB.Select("id", "repair_status").First(&current, taskID).Error; err != nil {
		return err
	}
	if current.RepairStatus == "comparing" || current.RepairStatus == "repairing" {
		return fmt.Errorf("数据修复任务执行中，不能重置任务")
	}
	var tables []models.SyncTaskTable
	if err := s.systemDB.Select("id").Where("task_id = ?", task.ID).Find(&tables).Error; err != nil {
		return err
	}
	tableIDs := make([]uint, 0, len(tables))
	for i := range tables {
		tableIDs = append(tableIDs, tables[i].ID)
	}
	if err := s.clearSnapshotState(tableIDs); err != nil {
		return err
	}
	if task.SyncType == "full_cdc" {
		// 删除 Binlog 检查点：启动时重新执行 SHOW MASTER STATUS 捕获当前位点，
		// 保证位点捕获先于全量扫描，扫描期间的源端变更由后续 CDC 幂等重放。
		// 旧 XA 残留属于被丢弃的位点区间，一并清除。
		if err := s.systemDB.Where("task_id = ?", task.ID).Delete(&models.SyncCDCCheckpoint{}).Error; err != nil {
			return err
		}
		if err := s.systemDB.Where("task_id = ?", task.ID).Delete(&models.SyncXAPreparedTransaction{}).Error; err != nil {
			return err
		}
		s.RecordTaskEvent(task, "task_reset", "control", "success", "任务已重置，将重新捕获 Binlog 位点并全量初始化", "", 0, 0)
		return nil
	}
	s.RecordTaskEvent(task, "task_reset", "control", "success", "任务已重置，将从头发起全量同步", "", 0, 0)
	return nil
}

func (s *SyncService) UpdateBinlogPosition(taskID uint, file string, position uint32) error {
	task, err := s.GetTask(taskID)
	if err != nil {
		return err
	}
	if task.RuntimeStatus != "paused" && task.RuntimeStatus != "stopped" && task.RuntimeStatus != "failed" {
		return fmt.Errorf("只有暂停、停止或失败状态才能修改 Binlog 位点")
	}
	if task.SyncType != "cdc" && task.SyncType != "full_cdc" {
		return fmt.Errorf("该任务不是 Binlog CDC 任务")
	}
	if file == "" || position < 4 || !binlogFilePattern.MatchString(file) {
		return fmt.Errorf("请填写有效的 Binlog file 和 position")
	}
	var checkpoint models.SyncCDCCheckpoint
	if err := s.systemDB.Where("task_id = ?", taskID).First(&checkpoint).Error; err != nil {
		return err
	}
	old := fmt.Sprintf("%s:%d", checkpoint.BinlogFile, checkpoint.BinlogPosition)
	if err := s.systemDB.Model(&checkpoint).Updates(map[string]interface{}{"binlog_file": file, "binlog_position": position, "last_event_at": nil}).Error; err != nil {
		return err
	}
	s.RecordTaskEvent(task, "checkpoint_changed", "control", "success", "Binlog 位点已修改", fmt.Sprintf("%s → %s:%d", old, file, position), 0, 0)
	return nil
}
