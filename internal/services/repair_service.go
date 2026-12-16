package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redgreat/mergewong/internal/database"
	"github.com/redgreat/mergewong/internal/models"
	"gorm.io/gorm"
)

const repairBatchSize = 5000

type RepairService struct {
	systemDB *gorm.DB
}

type RepairCompareRequest struct {
	CutoffTime   *time.Time `json:"cutoff_time"`
	CutoffFrom   *time.Time `json:"cutoff_from,omitempty"`
	CutoffColumn string     `json:"cutoff_column"`
	// 每个表独立的时间字段配置，key 为 task_table_id
	TableCutoffs      map[uint]string `json:"table_cutoffs"`
	AutoApply         bool            `json:"auto_apply"`
	IncludeMismatches bool            `json:"include_mismatches"`
}

type RepairDiffView struct {
	models.SyncRepairDiff
	Fields []RepairFieldDiff `json:"fields"`
}

type RepairFieldDiff struct {
	SourceField string      `json:"source_field"`
	TargetField string      `json:"target_field"`
	SourceValue interface{} `json:"source_value"`
	TargetValue interface{} `json:"target_value"`
	Equal       bool        `json:"equal"`
}

var repairCancels sync.Map
var repairTaskStateMu sync.Mutex

func NewRepairService() *RepairService {
	db, _ := database.GetManager().GetConnection("system")
	return &RepairService{systemDB: db}
}

func (s *RepairService) ListJobs(taskID uint) ([]models.SyncRepairJob, error) {
	var jobs []models.SyncRepairJob
	err := s.systemDB.Where("task_id = ?", taskID).Order("id DESC").Limit(10).Find(&jobs).Error
	return jobs, err
}

func (s *RepairService) ListDiffs(jobID uint, page, pageSize int) ([]RepairDiffView, int64, error) {
	var total int64
	query := s.systemDB.Model(&models.SyncRepairDiff{}).Where("job_id = ?", jobID)
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var diffs []models.SyncRepairDiff
	err := query.Order("id ASC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&diffs).Error
	if err != nil {
		return nil, 0, err
	}
	views, err := s.enrichDiffs(diffs)
	return views, total, err
}

func (s *RepairService) StartCompare(taskID uint, req RepairCompareRequest) (*models.SyncRepairJob, error) {
	task, err := NewSyncService().GetTask(taskID)
	if err != nil {
		return nil, err
	}
	req.CutoffColumn = strings.TrimSpace(req.CutoffColumn)
	if req.CutoffColumn != "" && !taskIdentifierPattern.MatchString(req.CutoffColumn) {
		return nil, fmt.Errorf("截止字段名不合法")
	}
	if req.CutoffFrom != nil && req.CutoffTime != nil && !req.CutoffFrom.Before(*req.CutoffTime) {
		return nil, fmt.Errorf("开始时间必须早于结束时间")
	}
	if req.AutoApply && (req.CutoffFrom == nil || req.CutoffTime == nil) {
		return nil, fmt.Errorf("按时间段补数需要开始和结束时间")
	}
	if req.AutoApply && len(req.TableCutoffs) == 0 && req.CutoffColumn == "" {
		return nil, fmt.Errorf("按时间段补数需要指定时间字段")
	}
	for _, column := range req.TableCutoffs {
		if !taskIdentifierPattern.MatchString(strings.TrimSpace(column)) {
			return nil, fmt.Errorf("时间字段名不合法")
		}
	}
	if task.ValidationStatus != "passed" {
		return nil, fmt.Errorf("任务预检查尚未通过")
	}
	now := time.Now()
	message := "正在对比"
	if req.AutoApply {
		message = "正在对比，完成后补入缺少的数据"
	}
	job := &models.SyncRepairJob{TaskID: taskID, JobType: "compare", Status: "running", CutoffTime: req.CutoffTime, CutoffFrom: req.CutoffFrom, CutoffColumn: req.CutoffColumn, TableCutoffs: req.TableCutoffs, AutoApply: req.AutoApply, IncludeMismatches: req.IncludeMismatches, Message: message, StartedAt: &now}
	if err := s.createJobExclusive(taskID, job); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	repairCancels.Store(job.ID, cancel)
	go s.runCompare(ctx, job.ID)
	return job, nil
}

func (s *RepairService) StartRepair(taskID, compareJobID uint, includeMismatches bool) (*models.SyncRepairJob, error) {
	task, err := NewSyncService().GetTask(taskID)
	if err != nil {
		return nil, err
	}
	var compare models.SyncRepairJob
	if err := s.systemDB.Where("id = ? AND task_id = ? AND job_type = ?", compareJobID, taskID, "compare").First(&compare).Error; err != nil {
		return nil, fmt.Errorf("对比任务不存在")
	}
	if compare.Status != "success" {
		return nil, fmt.Errorf("对比尚未完成")
	}
	types := repairDiffTypes(includeMismatches)
	var repairable int64
	if err := s.systemDB.Model(&models.SyncRepairDiff{}).Where("job_id = ? AND status IN ? AND diff_type IN ?", compare.ID, repairableDiffStatuses(), types).Count(&repairable).Error; err != nil {
		return nil, err
	}
	if repairable == 0 {
		if !includeMismatches {
			var mismatches int64
			_ = s.systemDB.Model(&models.SyncRepairDiff{}).Where("job_id = ? AND status = ? AND diff_type = ?", compare.ID, "pending", "mismatch").Count(&mismatches).Error
			if mismatches > 0 {
				return nil, fmt.Errorf("没有目标缺少的行。还有 %d 行字段不一致，需要单独选择覆盖", mismatches)
			}
		}
		return nil, fmt.Errorf("没有可补的差异")
	}
	now := time.Now()
	job := &models.SyncRepairJob{TaskID: taskID, JobType: "repair", Status: "running", SourceJobID: compare.ID, CutoffTime: compare.CutoffTime, CutoffFrom: compare.CutoffFrom, CutoffColumn: compare.CutoffColumn, TableCutoffs: compare.TableCutoffs, IncludeMismatches: includeMismatches, Message: "正在补数", PreviousStatus: task.RuntimeStatus, StartedAt: &now}
	if err := s.createJobExclusive(taskID, job); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	repairCancels.Store(job.ID, cancel)
	go s.runRepair(ctx, job.ID)
	return job, nil
}

func (s *RepairService) CancelJob(jobID uint) error {
	var job models.SyncRepairJob
	if err := s.systemDB.First(&job, jobID).Error; err != nil {
		return err
	}
	if job.Status != "running" && job.Status != "canceling" {
		return nil
	}
	if cancel, ok := repairCancels.Load(jobID); ok {
		_ = s.systemDB.Model(&job).Where("status IN ?", []string{"running", "canceling"}).Updates(map[string]interface{}{"status": "canceling", "message": "正在取消"}).Error
		cancel.(context.CancelFunc)()
		return nil
	}
	repairTaskStateMu.Lock()
	_ = s.systemDB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&job).Where("status IN ?", []string{"running", "canceling"}).Updates(map[string]interface{}{"status": "canceled", "message": "已取消", "finished_at": time.Now()}).Error; err != nil {
			return err
		}
		return tx.Model(&models.SyncTask{}).Where("id = ?", job.TaskID).Update("repair_status", "idle").Error
	}).Error
	repairTaskStateMu.Unlock()
	return nil
}

func (s *RepairService) RecoverInterruptedJobs() error {
	var jobs []models.SyncRepairJob
	if err := s.systemDB.Where("status IN ?", []string{"running", "canceling"}).Find(&jobs).Error; err != nil {
		return err
	}
	if len(jobs) == 0 {
		return nil
	}
	now := time.Now()
	taskIDs := make([]uint, 0, len(jobs))
	for _, job := range jobs {
		taskIDs = append(taskIDs, job.TaskID)
	}
	if err := s.systemDB.Model(&models.SyncRepairJob{}).Where("status IN ?", []string{"running", "canceling"}).Updates(map[string]interface{}{
		"status":       "failed",
		"message":      "服务重启导致任务中断，请重新发起",
		"error_detail": "服务重启时仍有数据修复任务在执行",
		"finished_at":  &now,
	}).Error; err != nil {
		return err
	}
	return s.systemDB.Model(&models.SyncTask{}).Where("id IN ?", taskIDs).Update("repair_status", "idle").Error
}

func (s *RepairService) ensureNoRunningJob(taskID uint) error {
	var count int64
	if err := s.systemDB.Model(&models.SyncRepairJob{}).Where("task_id = ? AND status IN ?", taskID, []string{"running", "canceling"}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("已有数据修复任务正在执行")
	}
	return nil
}

func (s *RepairService) createJobExclusive(taskID uint, job *models.SyncRepairJob) error {
	repairTaskStateMu.Lock()
	defer repairTaskStateMu.Unlock()
	if err := s.ensureNoRunningJob(taskID); err != nil {
		return err
	}
	if job.JobType == "repair" {
		var onboarding int64
		if err := s.systemDB.Model(&models.SyncTaskTable{}).Where("task_id = ? AND COALESCE(onboarding_file, '') != '' AND sync_state IN ?", taskID, []string{"initializing", "catching_up"}).Count(&onboarding).Error; err != nil {
			return err
		}
		if onboarding > 0 {
			return fmt.Errorf("新增同步对象仍在初始化，完成前不能补数")
		}
	}
	repairStatus := "comparing"
	if job.JobType == "repair" {
		repairStatus = "repairing"
	}
	return s.systemDB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(job).Error; err != nil {
			return err
		}
		return tx.Model(&models.SyncTask{}).Where("id = ?", taskID).Update("repair_status", repairStatus).Error
	})
}

func (s *RepairService) runCompare(ctx context.Context, jobID uint) {
	defer repairCancels.Delete(jobID)
	var job models.SyncRepairJob
	if err := s.systemDB.First(&job, jobID).Error; err != nil {
		return
	}
	err := s.compareJob(ctx, &job)
	// 不管 ctx 是否取消，都推进 finishJob（finishJob 内部会判断 ctx.Err() 写 canceled）
	s.finishJob(ctx, &job, err, "对比完成")
	if err != nil || ctx.Err() != nil || !job.AutoApply {
		return
	}
	repairJob, startErr := s.StartRepair(job.TaskID, job.ID, job.IncludeMismatches)
	if startErr != nil {
		_ = s.systemDB.Model(&models.SyncRepairJob{}).Where("id = ?", job.ID).Update("message", startErr.Error()).Error
		return
	}
	_ = s.systemDB.Model(&models.SyncRepairJob{}).Where("id = ?", job.ID).Update("message", fmt.Sprintf("对比完成，已开始补数 #%d", repairJob.ID)).Error
}

func (s *RepairService) compareJob(ctx context.Context, job *models.SyncRepairJob) error {
	task, err := NewSyncService().GetTask(job.TaskID)
	if err != nil {
		return err
	}
	sourceDB, err := database.GetManager().GetConnection(task.SourceDB)
	if err != nil {
		return err
	}
	targetDB, err := database.GetManager().GetConnection(task.TargetDB)
	if err != nil {
		return err
	}
	_ = s.systemDB.Where("job_id = ?", job.ID).Delete(&models.SyncRepairDiff{}).Error
	for i := range task.TaskTables {
		table := &task.TaskTables[i]
		// 如果传了 table_cutoffs 但当前表不在其中，说明用户选择了忽略此表
		if job.TableCutoffs != nil {
			if _, included := job.TableCutoffs[table.ID]; !included {
				continue
			}
		}
		if err := s.compareTable(ctx, job, task, table, sourceDB, targetDB); err != nil {
			return err
		}
	}
	return nil
}

func (s *RepairService) compareTable(ctx context.Context, job *models.SyncRepairJob, task *models.SyncTask, mapping *models.SyncTaskTable, sourceDB, targetDB *gorm.DB) error {
	sourceColumns, err := selectableSourceColumns(task, mapping, sourceDB)
	if err != nil {
		return err
	}
	pairs, err := syncColumnPairs(targetDB, mapping, sourceColumns)
	if err != nil {
		return err
	}
	sourceAllColumns, err := mysqlColumnNamesFromDB(sourceDB, mapping.SourceTable)
	if err != nil {
		return err
	}
	// 优先使用表级自定义时间字段，其次使用全局 cutoff_column
	cutoffColumn := ""
	if job.CutoffTime != nil || job.CutoffFrom != nil {
		configured := ""
		if tableCol, ok := job.TableCutoffs[mapping.ID]; ok {
			configured = strings.TrimSpace(tableCol)
		} else {
			configured = strings.TrimSpace(job.CutoffColumn)
		}
		if configured == "" {
			return fmt.Errorf("表 %s 按时间段对比需要指定时间字段", mapping.SourceTable)
		}
		if !containsString(sourceAllColumns, configured) {
			return fmt.Errorf("源表 %s 不存在时间字段 %s，请重新选择", mapping.SourceTable, configured)
		}
		cutoffColumn = configured
	}
	customWhere := strings.TrimSpace(mapping.CustomWhere)
	scanTargetExtras := customWhere == ""
	targetCutoffColumn := ""
	if scanTargetExtras {
		targetCutoffColumn, err = repairTargetCutoffColumn(mapping, cutoffColumn, targetDB)
		if err != nil {
			return err
		}
		if targetCutoffColumn != "" && !containsString(targetPairColumns(pairs), targetCutoffColumn) {
			return fmt.Errorf("时间字段 %s 未参与表 %s 的同步，不能用于目标端时间段对比", targetCutoffColumn, mapping.SourceTable)
		}
	}
	sourceTotal, err := countRepairRowsRange(sourceDB, mapping.SourceTable, cutoffColumn, job.CutoffFrom, job.CutoffTime, customWhere)
	if err != nil {
		return err
	}
	targetTotal := int64(0)
	if scanTargetExtras {
		targetTotal, err = countRepairRowsRange(targetDB, mapping.TargetTable, targetCutoffColumn, job.CutoffFrom, job.CutoffTime, "")
		if err != nil {
			return err
		}
	}
	s.addJobTotal(job.ID, sourceTotal+targetTotal)
	lastPK := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := readRepairRowsRange(sourceDB, mapping.SourceTable, mapping.SourcePrimaryKey, sourcePairColumns(pairs), lastPK, cutoffColumn, job.CutoffFrom, job.CutoffTime, customWhere)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		targetRows, err := readRowsByPKs(targetDB, mapping.TargetTable, mapping.TargetPrimaryKey, targetPairColumns(pairs), repairRowPKs(rows, mapping.SourcePrimaryKey))
		if err != nil {
			return err
		}
		diffs := make([]models.SyncRepairDiff, 0)
		for _, row := range rows {
			lastPK = valueString(row[mapping.SourcePrimaryKey])
			sourceHash := hashRepairRow(row, pairs, true)
			targetRow := targetRows[lastPK]
			if targetRow == nil {
				diffs = append(diffs, newRepairDiff(job, mapping, lastPK, lastPK, "missing_target", sourceHash, "", "目标缺少数据"))
			} else {
				targetHash := hashRepairRow(targetRow, pairs, false)
				if sourceHash != targetHash {
					diffs = append(diffs, newRepairDiff(job, mapping, lastPK, lastPK, "mismatch", sourceHash, targetHash, mismatchMessage(row, targetRow, pairs)))
				}
			}
		}
		if err := s.recordDiffs(job.ID, diffs); err != nil {
			return err
		}
		s.bumpJobProgress(job.ID, int64(len(rows)), 0, 0)
	}
	if !scanTargetExtras {
		return nil
	}
	return s.compareTargetExtras(ctx, job, mapping, sourceDB, targetDB, pairs, cutoffColumn, targetCutoffColumn)
}

func (s *RepairService) compareTargetExtras(ctx context.Context, job *models.SyncRepairJob, mapping *models.SyncTaskTable, sourceDB, targetDB *gorm.DB, pairs []syncColumnPair, sourceCutoffColumn, targetCutoffColumn string) error {
	lastPK := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 目标端也按相同时间段过滤
		rows, err := readRepairRowsRange(targetDB, mapping.TargetTable, mapping.TargetPrimaryKey, targetPairColumns(pairs), lastPK, targetCutoffColumn, job.CutoffFrom, job.CutoffTime, "")
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		var sourceRows map[string]map[string]interface{}
		if sourceCutoffColumn == "" {
			sourceRows, err = readRowsByPKs(sourceDB, mapping.SourceTable, mapping.SourcePrimaryKey, []string{mapping.SourcePrimaryKey}, repairRowPKs(rows, mapping.TargetPrimaryKey))
		} else {
			sourceRows, err = readRowsByPKsWithRangeMarker(sourceDB, mapping.SourceTable, mapping.SourcePrimaryKey, sourcePairColumns(pairs), repairRowPKs(rows, mapping.TargetPrimaryKey), sourceCutoffColumn, job.CutoffFrom, job.CutoffTime)
		}
		if err != nil {
			return err
		}
		diffs := make([]models.SyncRepairDiff, 0)
		for _, row := range rows {
			targetPK := valueString(row[mapping.TargetPrimaryKey])
			sourceRow := sourceRows[targetPK]
			if sourceRow == nil {
				// 按时间段追数时，源端在时间范围内的数据不应缺失；全量对比则标记
				diffs = append(diffs, newRepairDiff(job, mapping, targetPK, targetPK, "missing_source", "", hashRepairRow(row, pairs, false), "源端缺少数据"))
			} else if !repairRowInRange(sourceRow) {
				sourceHash := hashRepairRow(sourceRow, pairs, true)
				targetHash := hashRepairRow(row, pairs, false)
				if sourceHash != targetHash {
					diffs = append(diffs, newRepairDiff(job, mapping, targetPK, targetPK, "mismatch", sourceHash, targetHash, mismatchMessage(sourceRow, row, pairs)))
				}
			}
			lastPK = targetPK
		}
		if err := s.recordDiffs(job.ID, diffs); err != nil {
			return err
		}
		s.bumpJobProgress(job.ID, int64(len(rows)), 0, 0)
	}
}

func (s *RepairService) runRepair(ctx context.Context, jobID uint) {
	defer repairCancels.Delete(jobID)
	var job models.SyncRepairJob
	if err := s.systemDB.First(&job, jobID).Error; err != nil {
		return
	}
	err := s.repairJob(ctx, &job)
	s.finishJob(ctx, &job, err, "补数完成")
}

func repairDiffTypes(includeMismatches bool) []string {
	if includeMismatches {
		return []string{"missing_target", "mismatch"}
	}
	return []string{"missing_target"}
}

func repairableDiffStatuses() []string {
	return []string{"pending", "failed"}
}

// ParseRepairTime 解析补数时间。支持 RFC3339 和本地时间。
func ParseRepairTime(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, fmt.Errorf("时间为空")
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	if parsed, err := time.ParseInLocation("2006-01-02T15:04:05", value, time.Local); err == nil {
		return parsed, nil
	}
	if parsed, err := time.ParseInLocation("2006-01-02T15:04", value, time.Local); err == nil {
		return parsed, nil
	}
	if parsed, err := time.ParseInLocation("2006-01-02 15:04", value, time.Local); err == nil {
		return parsed, nil
	}
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", value, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("时间格式错误")
	}
	return parsed, nil
}

func (s *RepairService) repairJob(ctx context.Context, job *models.SyncRepairJob) (err error) {
	syncSvc := NewSyncService()
	task, err := syncSvc.GetTask(job.TaskID)
	if err != nil {
		return err
	}
	for i := range task.TaskTables {
		if task.TaskTables[i].OnboardingFile != "" && (task.TaskTables[i].SyncState == "initializing" || task.TaskTables[i].SyncState == "catching_up") {
			return fmt.Errorf("新增同步对象 %s 仍在初始化，完成前不能补数", task.TaskTables[i].SourceTable)
		}
	}
	continuousSync := task.SyncType == "cdc" || task.SyncType == "full_cdc"
	wasRunning := continuousSync && (task.RuntimeStatus == "initializing" || task.RuntimeStatus == "catching_up" || task.RuntimeStatus == "cdc_running")
	var releaseLock func()
	defer func() {
		if releaseLock != nil {
			releaseLock()
		}
		updates := map[string]interface{}{"repair_status": "idle"}
		onboardingActive := wasRunning && tableOnboardingInProgress(syncSvc, task.ID)
		if wasRunning {
			if onboardingActive {
				updates["last_run_message"] = "补数结束，但新增同步对象仍在初始化，待其合并后恢复实时同步"
			} else if err != nil {
				updates["last_run_message"] = "补数未完成，正在恢复实时同步"
			} else {
				updates["last_run_message"] = "补数完成，正在恢复实时同步"
			}
		}
		_ = syncSvc.UpdateTask(task.ID, updates)
		if wasRunning && !onboardingActive {
			go resumeTaskAfterRepair(syncSvc, task.ID)
		}
	}()
	if wasRunning {
		if err = syncSvc.PauseTask(task.ID); err != nil {
			return err
		}
	}
	_ = syncSvc.UpdateTask(task.ID, map[string]interface{}{"repair_status": "repairing", "last_run_message": "正在等待同步链路停止后开始补数"})
	releaseLock, err = acquireTaskRunLockWait(ctx, task.ID)
	if err != nil {
		return err
	}
	_ = syncSvc.UpdateTask(task.ID, map[string]interface{}{"last_run_message": "同步链路已停止，正在补数"})

	sourceDB, err := database.GetManager().GetConnection(task.SourceDB)
	if err != nil {
		return err
	}
	targetDB, err := database.GetManager().GetConnection(task.TargetDB)
	if err != nil {
		return err
	}
	diffJobID := job.SourceJobID
	if diffJobID == 0 {
		diffJobID = job.ID
	}
	types := repairDiffTypes(job.IncludeMismatches)
	statuses := repairableDiffStatuses()
	var total int64
	if err = s.systemDB.Model(&models.SyncRepairDiff{}).Where("job_id = ? AND status IN ? AND diff_type IN ?", diffJobID, statuses, types).Count(&total).Error; err != nil {
		return err
	}
	s.addJobTotal(job.ID, total)
	tableByID := map[uint]*models.SyncTaskTable{}
	for i := range task.TaskTables {
		tableByID[task.TaskTables[i].ID] = &task.TaskTables[i]
	}
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		var chunk []models.SyncRepairDiff
		if err = s.systemDB.Where("job_id = ? AND status IN ? AND diff_type IN ?", diffJobID, statuses, types).Order("id ASC").Limit(repairBatchSize).Find(&chunk).Error; err != nil {
			return err
		}
		if len(chunk) == 0 {
			break
		}
		if err = s.repairDiffChunk(job.ID, task, sourceDB, targetDB, tableByID, chunk); err != nil {
			return err
		}
	}
	if err = s.systemDB.Model(&models.SyncRepairDiff{}).Where("job_id = ? AND status = ? AND diff_type = ?", diffJobID, "pending", "missing_source").Updates(map[string]interface{}{"status": "skipped", "message": "目标多余数据默认不删除"}).Error; err != nil {
		return err
	}
	return nil
}

func tableOnboardingInProgress(syncSvc *SyncService, taskID uint) bool {
	var count int64
	if err := syncSvc.systemDB.Model(&models.SyncTaskTable{}).Where("task_id = ? AND COALESCE(onboarding_file, '') != '' AND sync_state IN ?", taskID, []string{"initializing", "catching_up"}).Count(&count).Error; err != nil {
		return true
	}
	return count > 0
}

func resumeTaskAfterRepair(syncSvc *SyncService, taskID uint) {
	if err := syncSvc.ResumeTask(taskID); err != nil {
		_ = syncSvc.UpdateTask(taskID, map[string]interface{}{"last_run_message": "补数结束后自动恢复实时同步失败: " + err.Error()})
		if task, getErr := syncSvc.GetTask(taskID); getErr == nil {
			syncSvc.RecordTaskEvent(task, "repair_auto_resume_failed", "control", "failed", "补数后自动恢复实时同步失败", err.Error(), 0, 0)
			_ = NewAlertService().SendTaskAlert(context.Background(), task, "error", "补数后自动恢复实时同步失败\n任务："+task.Name+"\n错误："+err.Error())
		}
	}
}

func (s *RepairService) repairDiffChunk(jobID uint, task *models.SyncTask, sourceDB, targetDB *gorm.DB, tableByID map[uint]*models.SyncTaskTable, chunk []models.SyncRepairDiff) error {
	diffsByTable := map[uint][]models.SyncRepairDiff{}
	for _, diff := range chunk {
		diffsByTable[diff.TaskTableID] = append(diffsByTable[diff.TaskTableID], diff)
	}
	for tableID, tableDiffs := range diffsByTable {
		mapping := tableByID[tableID]
		if mapping == nil {
			if err := s.systemDB.Model(&models.SyncRepairDiff{}).Where("id IN ?", repairDiffIDs(tableDiffs)).Updates(map[string]interface{}{"status": "skipped", "message": "同步表已不存在"}).Error; err != nil {
				return err
			}
			s.bumpJobProgress(jobID, int64(len(tableDiffs)), 0, 0)
			continue
		}
		sourceColumns, err := selectableSourceColumns(task, mapping, sourceDB)
		if err != nil {
			return err
		}
		rowsByPK, err := readSourceRowsByPKs(sourceDB, mapping.SourceTable, mapping.SourcePrimaryKey, sourceColumns, repairDiffPKs(tableDiffs), mapping.CustomWhere)
		if err != nil {
			return err
		}
		writeRows := make([]map[string]interface{}, 0, len(tableDiffs))
		repairedIDs := make([]uint, 0, len(tableDiffs))
		skippedIDs := make([]uint, 0)
		for _, diff := range tableDiffs {
			row := rowsByPK[diff.SourcePK]
			if row == nil {
				skippedIDs = append(skippedIDs, diff.ID)
				continue
			}
			writeRows = append(writeRows, row)
			repairedIDs = append(repairedIDs, diff.ID)
		}
		if len(writeRows) > 0 {
			if err := writeMySQLBatch(targetDB, mapping, sourceColumns, writeRows); err != nil {
				_ = s.systemDB.Model(&models.SyncRepairDiff{}).Where("id IN ?", repairedIDs).Updates(map[string]interface{}{"status": "failed", "message": err.Error()}).Error
				return err
			}
			if err := s.systemDB.Model(&models.SyncRepairDiff{}).Where("id IN ?", repairedIDs).Updates(map[string]interface{}{"status": "repaired", "message": "已补数"}).Error; err != nil {
				return err
			}
		}
		if len(skippedIDs) > 0 {
			if err := s.systemDB.Model(&models.SyncRepairDiff{}).Where("id IN ?", skippedIDs).Updates(map[string]interface{}{"status": "skipped", "message": "源端已不存在或已不满足同步过滤条件"}).Error; err != nil {
				return err
			}
		}
		s.bumpJobProgress(jobID, int64(len(tableDiffs)), 0, int64(len(repairedIDs)))
	}
	return nil
}

func (s *RepairService) finishJob(ctx context.Context, job *models.SyncRepairJob, err error, successMessage string) {
	now := time.Now()
	updates := map[string]interface{}{"finished_at": &now}
	if err != nil {
		if ctx.Err() != nil {
			updates["status"] = "canceled"
			updates["message"] = "已取消"
		} else {
			updates["status"] = "failed"
			updates["message"] = "执行失败"
			updates["error_detail"] = err.Error()
		}
	} else {
		updates["status"] = "success"
		updates["message"] = successMessage
		updates["progress_percent"] = 100
	}
	repairTaskStateMu.Lock()
	_ = s.systemDB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(job).Where("id = ? AND status IN ?", job.ID, []string{"running", "canceling"}).Updates(updates).Error; err != nil {
			return err
		}
		return tx.Model(&models.SyncTask{}).Where("id = ?", job.TaskID).Update("repair_status", "idle").Error
	}).Error
	repairTaskStateMu.Unlock()
}

func (s *RepairService) enrichDiffs(diffs []models.SyncRepairDiff) ([]RepairDiffView, error) {
	views := make([]RepairDiffView, 0, len(diffs))
	if len(diffs) == 0 {
		return views, nil
	}
	task, err := NewSyncService().GetTask(diffs[0].TaskID)
	if err != nil {
		return nil, err
	}
	sourceDB, err := database.GetManager().GetConnection(task.SourceDB)
	if err != nil {
		return nil, err
	}
	targetDB, err := database.GetManager().GetConnection(task.TargetDB)
	if err != nil {
		return nil, err
	}
	tableByID := map[uint]*models.SyncTaskTable{}
	for i := range task.TaskTables {
		tableByID[task.TaskTables[i].ID] = &task.TaskTables[i]
	}
	for _, diff := range diffs {
		view := RepairDiffView{SyncRepairDiff: diff}
		mapping := tableByID[diff.TaskTableID]
		if mapping == nil {
			views = append(views, view)
			continue
		}
		sourceColumns, err := selectableSourceColumns(task, mapping, sourceDB)
		if err != nil {
			return nil, err
		}
		pairs, err := syncColumnPairs(targetDB, mapping, sourceColumns)
		if err != nil {
			return nil, err
		}
		sourceRow, err := readSingleSourceRow(sourceDB, mapping.SourceTable, mapping.SourcePrimaryKey, sourcePairColumns(pairs), diff.SourcePK)
		if err != nil {
			return nil, err
		}
		targetRow, err := readSingleSourceRow(targetDB, mapping.TargetTable, mapping.TargetPrimaryKey, targetPairColumns(pairs), diff.TargetPK)
		if err != nil {
			return nil, err
		}
		view.Fields = compareRepairFields(sourceRow, targetRow, pairs)
		views = append(views, view)
	}
	return views, nil
}

func newRepairDiff(job *models.SyncRepairJob, mapping *models.SyncTaskTable, sourcePK, targetPK, diffType, sourceHash, targetHash, message string) models.SyncRepairDiff {
	return models.SyncRepairDiff{JobID: job.ID, TaskID: job.TaskID, TaskTableID: mapping.ID, SourceTable: mapping.SourceTable, TargetTable: mapping.TargetTable, SourcePK: sourcePK, TargetPK: targetPK, DiffType: diffType, SourceHash: sourceHash, TargetHash: targetHash, Status: "pending", Message: message}
}

func (s *RepairService) recordDiffs(jobID uint, diffs []models.SyncRepairDiff) error {
	if len(diffs) == 0 {
		return nil
	}
	if err := s.systemDB.CreateInBatches(diffs, 500).Error; err != nil {
		return err
	}
	s.bumpJobProgress(jobID, 0, int64(len(diffs)), 0)
	return nil
}

func (s *RepairService) addJobTotal(jobID uint, total int64) {
	if total <= 0 {
		return
	}
	_ = s.systemDB.Model(&models.SyncRepairJob{}).Where("id = ?", jobID).Update("total_rows", gorm.Expr("total_rows + ?", total)).Error
}

func (s *RepairService) bumpJobProgress(jobID uint, processed, diffs, repaired int64) {
	_ = s.systemDB.Model(&models.SyncRepairJob{}).Where("id = ?", jobID).Updates(map[string]interface{}{
		"processed_rows":   gorm.Expr("processed_rows + ?", processed),
		"diff_rows":        gorm.Expr("diff_rows + ?", diffs),
		"repaired_rows":    gorm.Expr("repaired_rows + ?", repaired),
		"progress_percent": gorm.Expr("CASE WHEN total_rows > 0 AND (processed_rows + ?) * 100.0 / total_rows > 99.9 THEN 99.9 WHEN total_rows > 0 THEN (processed_rows + ?) * 100.0 / total_rows ELSE progress_percent END", processed, processed),
	}).Error
}

func repairTargetCutoffColumn(mapping *models.SyncTaskTable, sourceCutoffColumn string, targetDB *gorm.DB) (string, error) {
	if sourceCutoffColumn == "" {
		return "", nil
	}
	targetColumn := mappedColumn(mapping.FieldMapping, sourceCutoffColumn)
	targetColumns, err := mysqlColumnNamesFromDB(targetDB, mapping.TargetTable)
	if err != nil {
		return "", err
	}
	if !containsString(targetColumns, targetColumn) {
		return "", fmt.Errorf("目标表 %s 缺少时间字段 %s（源字段 %s）", mapping.TargetTable, targetColumn, sourceCutoffColumn)
	}
	return targetColumn, nil
}

func appendRepairFilters(wheres []string, params []interface{}, cutoffColumn string, fromTime, toTime *time.Time, customWhere string) ([]string, []interface{}) {
	if cutoffColumn != "" {
		if fromTime != nil {
			wheres = append(wheres, quoteMySQL(cutoffColumn)+" >= ?")
			params = append(params, *fromTime)
		}
		if toTime != nil {
			wheres = append(wheres, quoteMySQL(cutoffColumn)+" <= ?")
			params = append(params, *toTime)
		}
	}
	if strings.TrimSpace(customWhere) != "" {
		wheres = append(wheres, "("+customWhere+")")
	}
	return wheres, params
}

func countRepairRows(db *gorm.DB, table, cutoffColumn string, cutoffTime *time.Time) (int64, error) {
	return countRepairRowsRange(db, table, cutoffColumn, nil, cutoffTime, "")
}

func countRepairRowsRange(db *gorm.DB, table, cutoffColumn string, fromTime, toTime *time.Time, customWhere string) (int64, error) {
	query := "SELECT COUNT(*) AS cnt FROM " + quoteMySQL(table)
	params := []interface{}{}
	wheres := []string{}
	wheres, params = appendRepairFilters(wheres, params, cutoffColumn, fromTime, toTime, customWhere)
	if len(wheres) > 0 {
		query += " WHERE " + strings.Join(wheres, " AND ")
	}
	var count int64
	if err := db.Raw(query, params...).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func readRepairRows(db *gorm.DB, table, pk string, columns []string, lastPK, cutoffColumn string, cutoffTime *time.Time) ([]map[string]interface{}, error) {
	return readRepairRowsRange(db, table, pk, columns, lastPK, cutoffColumn, nil, cutoffTime, "")
}

func readRepairRowsRange(db *gorm.DB, table, pk string, columns []string, lastPK, cutoffColumn string, fromTime, toTime *time.Time, customWhere string) ([]map[string]interface{}, error) {
	selectList := quotedColumns(columns)
	query := "SELECT " + strings.Join(selectList, ",") + " FROM " + quoteMySQL(table)
	params := []interface{}{}
	wheres := []string{}
	if lastPK != "" {
		wheres = append(wheres, quoteMySQL(pk)+" > ?")
		params = append(params, lastPK)
	}
	wheres, params = appendRepairFilters(wheres, params, cutoffColumn, fromTime, toTime, customWhere)
	if len(wheres) > 0 {
		query += " WHERE " + strings.Join(wheres, " AND ")
	}
	query += " ORDER BY " + quoteMySQL(pk) + fmt.Sprintf(" LIMIT %d", repairBatchSize)
	return scanRows(db, query, params...)
}

func readSingleSourceRow(db *gorm.DB, table, pk string, columns []string, pkValue string) (map[string]interface{}, error) {
	rows, err := scanRows(db, "SELECT "+strings.Join(quotedColumns(columns), ",")+" FROM "+quoteMySQL(table)+" WHERE "+quoteMySQL(pk)+" = ? LIMIT 1", pkValue)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func buildRowsByPKsWithRangeMarkerQuery(table, pk string, columns []string, pkValues []string, cutoffColumn string, fromTime, toTime *time.Time) (string, []interface{}) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(pkValues)), ",")
	pkArgs := make([]interface{}, len(pkValues))
	for i := range pkValues {
		pkArgs[i] = pkValues[i]
	}
	timeArgs := []interface{}{}
	marker := "1"
	if cutoffColumn != "" {
		parts := []string{}
		if fromTime != nil {
			parts = append(parts, quoteMySQL(cutoffColumn)+" >= ?")
			timeArgs = append(timeArgs, *fromTime)
		}
		if toTime != nil {
			parts = append(parts, quoteMySQL(cutoffColumn)+" <= ?")
			timeArgs = append(timeArgs, *toTime)
		}
		if len(parts) > 0 {
			marker = "(" + strings.Join(parts, " AND ") + ")"
		}
	}
	args := append(timeArgs, pkArgs...)
	query := "SELECT " + strings.Join(quotedColumns(columns), ",") + ", " + marker + " AS " + quoteMySQL("__repair_in_range") + " FROM " + quoteMySQL(table) + " WHERE " + quoteMySQL(pk) + " IN (" + placeholders + ")"
	return query, args
}

func readRowsByPKsWithRangeMarker(db *gorm.DB, table, pk string, columns []string, pkValues []string, cutoffColumn string, fromTime, toTime *time.Time) (map[string]map[string]interface{}, error) {
	if len(pkValues) == 0 {
		return map[string]map[string]interface{}{}, nil
	}
	query, args := buildRowsByPKsWithRangeMarkerQuery(table, pk, columns, pkValues, cutoffColumn, fromTime, toTime)
	rows, err := scanRows(db, query, args...)
	if err != nil {
		return nil, err
	}
	result := map[string]map[string]interface{}{}
	for _, row := range rows {
		result[valueString(row[pk])] = row
	}
	return result, nil
}

func repairRowInRange(row map[string]interface{}) bool {
	value, ok := row["__repair_in_range"]
	if !ok {
		return true
	}
	return valueString(value) == "1"
}

func readSourceRowsByPKs(db *gorm.DB, table, pk string, columns []string, pkValues []string, customWhere string) (map[string]map[string]interface{}, error) {
	return readRowsByPKsWithFilter(db, table, pk, columns, pkValues, "", nil, nil, customWhere)
}

func readRowsByPKs(db *gorm.DB, table, pk string, columns []string, pkValues []string) (map[string]map[string]interface{}, error) {
	return readRowsByPKsWithFilter(db, table, pk, columns, pkValues, "", nil, nil, "")
}

func readRowsByPKsWithFilter(db *gorm.DB, table, pk string, columns []string, pkValues []string, cutoffColumn string, fromTime, toTime *time.Time, customWhere string) (map[string]map[string]interface{}, error) {
	if len(pkValues) == 0 {
		return map[string]map[string]interface{}{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(pkValues)), ",")
	args := make([]interface{}, len(pkValues))
	for i := range pkValues {
		args[i] = pkValues[i]
	}
	query := "SELECT " + strings.Join(quotedColumns(columns), ",") + " FROM " + quoteMySQL(table) + " WHERE " + quoteMySQL(pk) + " IN (" + placeholders + ")"
	if cutoffColumn != "" {
		if fromTime != nil {
			query += " AND " + quoteMySQL(cutoffColumn) + " >= ?"
			args = append(args, *fromTime)
		}
		if toTime != nil {
			query += " AND " + quoteMySQL(cutoffColumn) + " <= ?"
			args = append(args, *toTime)
		}
	}
	if strings.TrimSpace(customWhere) != "" {
		query += " AND (" + customWhere + ")"
	}
	rows, err := scanRows(db, query, args...)
	if err != nil {
		return nil, err
	}
	result := map[string]map[string]interface{}{}
	for _, row := range rows {
		result[valueString(row[pk])] = row
	}
	return result, nil
}

func repairRowPKs(rows []map[string]interface{}, pk string) []string {
	pks := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		value := valueString(row[pk])
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		pks = append(pks, value)
	}
	return pks
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func repairDiffPKs(diffs []models.SyncRepairDiff) []string {
	pks := make([]string, len(diffs))
	for i := range diffs {
		pks[i] = diffs[i].SourcePK
	}
	return pks
}

func repairDiffIDs(diffs []models.SyncRepairDiff) []uint {
	ids := make([]uint, len(diffs))
	for i := range diffs {
		ids[i] = diffs[i].ID
	}
	return ids
}

func sourcePKExists(db *gorm.DB, table, pk, pkValue, cutoffColumn string, cutoffTime *time.Time) (bool, error) {
	query := "SELECT " + quoteMySQL(pk) + " FROM " + quoteMySQL(table) + " WHERE " + quoteMySQL(pk) + " = ?"
	params := []interface{}{pkValue}
	if cutoffTime != nil && cutoffColumn != "" {
		query += " AND " + quoteMySQL(cutoffColumn) + " <= ?"
		params = append(params, *cutoffTime)
	}
	query += " LIMIT 1"
	rows, err := scanRows(db, query, params...)
	return len(rows) > 0, err
}

func scanRows(db *gorm.DB, query string, params ...interface{}) ([]map[string]interface{}, error) {
	rows, err := db.Raw(query, params...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := []map[string]interface{}{}
	for rows.Next() {
		values, pointers := make([]interface{}, len(columns)), make([]interface{}, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := map[string]interface{}{}
		for i, column := range columns {
			row[column] = normalizeMySQLScannedValue(values[i])
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func hashRepairRow(row map[string]interface{}, pairs []syncColumnPair, source bool) string {
	values := map[string]interface{}{}
	for _, pair := range pairs {
		key := pair.target
		sourceKey := pair.source
		if source {
			values[key] = comparableValue(row[sourceKey])
		} else {
			values[key] = comparableValue(row[key])
		}
	}
	bytes, _ := json.Marshal(values)
	sum := sha256.Sum256(bytes)
	return hex.EncodeToString(sum[:])
}

func mismatchMessage(sourceRow, targetRow map[string]interface{}, pairs []syncColumnPair) string {
	fields := []string{}
	for _, field := range compareRepairFields(sourceRow, targetRow, pairs) {
		if !field.Equal {
			fields = append(fields, field.TargetField)
		}
	}
	if len(fields) == 0 {
		return "字段值不一致"
	}
	if len(fields) > 8 {
		fields = append(fields[:8], fmt.Sprintf("等 %d 个字段", len(fields)))
	}
	return "字段值不一致: " + strings.Join(fields, ", ")
}

func compareRepairFields(sourceRow, targetRow map[string]interface{}, pairs []syncColumnPair) []RepairFieldDiff {
	fields := make([]RepairFieldDiff, 0, len(pairs))
	for _, pair := range pairs {
		sourceValue := valueFromRow(sourceRow, pair.source)
		targetValue := valueFromRow(targetRow, pair.target)
		fields = append(fields, RepairFieldDiff{
			SourceField: pair.source,
			TargetField: pair.target,
			SourceValue: displayRepairValue(sourceValue),
			TargetValue: displayRepairValue(targetValue),
			Equal:       comparableValue(sourceValue) == comparableValue(targetValue),
		})
	}
	return fields
}

func valueFromRow(row map[string]interface{}, key string) interface{} {
	if row == nil {
		return nil
	}
	return row[key]
}

func displayRepairValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case time.Time:
		return typed.Format("2006-01-02 15:04:05.999999")
	case []byte:
		return string(typed)
	default:
		return typed
	}
}

func comparableValue(value interface{}) string {
	switch typed := value.(type) {
	case nil:
		return "<NULL>"
	case time.Time:
		return normalizeTimeComparable(typed)
	case []byte:
		return comparableString(string(typed))
	case string:
		return comparableString(typed)
	case bool:
		if typed {
			return "1"
		}
		return "0"
	case int:
		return strconv.FormatInt(int64(typed), 10)
	case int8:
		return strconv.FormatInt(int64(typed), 10)
	case int16:
		return strconv.FormatInt(int64(typed), 10)
	case int32:
		return strconv.FormatInt(int64(typed), 10)
	case int64:
		return strconv.FormatInt(typed, 10)
	case uint:
		return strconv.FormatUint(uint64(typed), 10)
	case uint8:
		return strconv.FormatUint(uint64(typed), 10)
	case uint16:
		return strconv.FormatUint(uint64(typed), 10)
	case uint32:
		return strconv.FormatUint(uint64(typed), 10)
	case uint64:
		return strconv.FormatUint(typed, 10)
	case float32:
		return strconv.FormatFloat(float64(typed), 'f', -1, 32)
	case float64:
		if math.IsNaN(typed) {
			return "NaN"
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		return fmt.Sprint(typed)
	}
}

func comparableString(value string) string {
	if parsed, ok := parseComparableTime(value); ok {
		return normalizeTimeComparable(parsed)
	}
	return value
}

func parseComparableTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05.999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func normalizeTimeComparable(value time.Time) string {
	return value.Format("2006-01-02 15:04:05.999999")
}

func sourcePairColumns(pairs []syncColumnPair) []string {
	columns := make([]string, len(pairs))
	for i := range pairs {
		columns[i] = pairs[i].source
	}
	return columns
}

func targetPairColumns(pairs []syncColumnPair) []string {
	columns := make([]string, len(pairs))
	for i := range pairs {
		columns[i] = pairs[i].target
	}
	return columns
}

func quotedColumns(columns []string) []string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = quoteMySQL(column)
	}
	return quoted
}
