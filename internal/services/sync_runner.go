package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redgreat/mergewong/internal/database"
	"github.com/redgreat/mergewong/internal/models"
	"gorm.io/gorm"
)

const (
	defaultSyncBatchSize       = 5000
	defaultSnapshotTableWorker = 4
	defaultSnapshotShardWorker = 4
	maxMySQLPlaceholders       = 65535
)

var taskRunLocks sync.Map
var ErrTaskPaused = errors.New("任务已暂停")
var ErrTaskAlreadyRunning = errors.New("同一任务正在执行，不能重叠运行")
var ErrTaskPausedByUser = errors.New("任务处于暂停状态，跳过本次定时调度")
var mysqlColumnNameCache sync.Map

func snapshotBatchSize(task *models.SyncTask) int {
	return currentSnapshotTuning(task).batchSize
}

func snapshotTableWorkers(task *models.SyncTask) int {
	return currentSnapshotTuning(task).tableWorkers
}

func snapshotShardWorkers(task *models.SyncTask) int {
	return currentSnapshotTuning(task).shardWorkers
}

func currentSnapshotTuning(task *models.SyncTask) snapshotTuning {
	tuning := snapshotTuning{
		batchSize:    defaultSyncBatchSize,
		tableWorkers: defaultSnapshotTableWorker,
		shardWorkers: defaultSnapshotShardWorker,
	}
	cpuCount := runtime.NumCPU()
	memoryTotal := uint64(0)
	if snapshot, err := systemMemory(); err == nil {
		memoryTotal = snapshot.Total
	}
	// 同步是 IO 密集型负载，瓶颈在两端数据库而非本机 CPU，
	// 除真正的小机器外都应保持多表并发与表内分片并行。
	switch {
	case cpuCount <= 2 || (memoryTotal > 0 && memoryTotal <= 4*1024*1024*1024):
		tuning.batchSize = 1000
		tuning.tableWorkers = 1
		tuning.shardWorkers = 2
	case cpuCount <= 4 || (memoryTotal > 0 && memoryTotal <= 8*1024*1024*1024):
		tuning.batchSize = 2000
		tuning.tableWorkers = 2
		tuning.shardWorkers = 2
	case cpuCount <= 8 || (memoryTotal > 0 && memoryTotal <= 16*1024*1024*1024):
		tuning.batchSize = 2000
		tuning.tableWorkers = 4
		tuning.shardWorkers = 4
	}
	tuning.batchSize = envPositiveInt("MERGEWONG_SYNC_BATCH_SIZE", tuning.batchSize)
	tuning.tableWorkers = envPositiveInt("MERGEWONG_SNAPSHOT_TABLE_WORKERS", tuning.tableWorkers)
	tuning.shardWorkers = envPositiveInt("MERGEWONG_SNAPSHOT_SHARD_WORKERS", tuning.shardWorkers)
	if task != nil {
		if task.SyncBatchSize > 0 {
			tuning.batchSize = task.SyncBatchSize
		}
		if task.SnapshotTableWorkers > 0 {
			tuning.tableWorkers = task.SnapshotTableWorkers
		}
		if task.SnapshotShardWorkers > 0 {
			tuning.shardWorkers = task.SnapshotShardWorkers
		}
	}
	if tuning.batchSize < 100 {
		tuning.batchSize = 100
	}
	if tuning.tableWorkers < 1 {
		tuning.tableWorkers = 1
	}
	if tuning.shardWorkers < 1 {
		tuning.shardWorkers = 1
	}
	return tuning
}

func envPositiveInt(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		return fallback
	}
	return number
}

type snapshotTuning struct {
	batchSize    int
	tableWorkers int
	shardWorkers int
}

func acquireTaskRunLock(taskID uint) (func(), error) {
	value, _ := taskRunLocks.LoadOrStore(taskID, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	if !lock.TryLock() {
		return nil, ErrTaskAlreadyRunning
	}
	return lock.Unlock, nil
}

func acquireTaskRunLockWait(ctx context.Context, taskID uint) (func(), error) {
	value, _ := taskRunLocks.LoadOrStore(taskID, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	for {
		if lock.TryLock() {
			return lock.Unlock, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// isFullSnapshotTask 判断任务是否为按轮次重复执行的全量任务。
func isFullSnapshotTask(task *models.SyncTask) bool {
	return task.SyncType == "full" && len(task.TaskTables) > 0
}

// beginFullSnapshotRound 判定本次全量执行是"续跑"还是"新一轮"。
//
// 上一轮所有表都已跑完（每张表都有 completed 检查点）时，视为新一轮：清空快照断点后
// 从第一行重新同步，这样定时任务每天都会重新同步一遍，而不是因为检查点已存在直接跳过。
// 只要还有表没跑完，就保持断点续跑，避免暂停/中断恢复时把已经同步完的表再清空重来。
func (s *SyncService) beginFullSnapshotRound(task *models.SyncTask) (bool, error) {
	if !isFullSnapshotTask(task) {
		return false, nil
	}
	tableIDs := make([]uint, 0, len(task.TaskTables))
	for i := range task.TaskTables {
		tableIDs = append(tableIDs, task.TaskTables[i].ID)
	}
	var completed int64
	if err := s.systemDB.Model(&models.SyncCheckpoint{}).
		Where("task_table_id IN ? AND completed = ?", tableIDs, true).
		Count(&completed).Error; err != nil {
		return false, err
	}
	if completed < int64(len(tableIDs)) {
		return false, nil
	}
	if err := s.clearSnapshotState(tableIDs); err != nil {
		return false, err
	}
	return true, nil
}

// clearSnapshotState 清空指定表的全量断点（检查点与分片检查点），并重置表进度展示。
func (s *SyncService) clearSnapshotState(tableIDs []uint) error {
	if len(tableIDs) == 0 {
		return nil
	}
	return s.systemDB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("task_table_id IN ?", tableIDs).Delete(&models.SyncCheckpoint{}).Error; err != nil {
			return err
		}
		if err := tx.Where("task_table_id IN ?", tableIDs).Delete(&models.SyncSnapshotShardCheckpoint{}).Error; err != nil {
			return err
		}
		return tx.Model(&models.SyncTaskTable{}).Where("id IN ?", tableIDs).Updates(map[string]interface{}{
			"sync_state": "pending", "snapshot_total": 0, "snapshot_processed": 0, "progress_percent": 0, "progress_message": "",
		}).Error
	})
}

func (s *SyncService) syncValidatedTask(task *models.SyncTask) (int64, error) {
	sourceDB, err := database.GetManager().GetConnection(task.SourceDB)
	if err != nil {
		return 0, err
	}
	targetDB, err := database.GetManager().GetConnection(task.TargetDB)
	if err != nil {
		return 0, err
	}
	var total int64
	var totalMu sync.Mutex
	sem := make(chan struct{}, snapshotTableWorkers(task))
	errCh := make(chan error, len(task.TaskTables))
	var wg sync.WaitGroup
	for i := range task.TaskTables {
		mapping := &task.TaskTables[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rows, err := s.syncValidatedTable(task, mapping, sourceDB, targetDB)
			if err != nil {
				_ = updateTaskTableProgress(s.systemDB, mapping.ID, map[string]interface{}{"sync_state": "failed", "progress_message": err.Error()})
				errCh <- fmt.Errorf("表 %s 同步失败: %w", mapping.SourceTable, err)
				return
			}
			totalMu.Lock()
			total += rows
			totalMu.Unlock()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *SyncService) syncValidatedTable(task *models.SyncTask, mapping *models.SyncTaskTable, sourceDB, targetDB *gorm.DB) (int64, error) {
	if mapping.SourcePrimaryKey == "" || mapping.TargetPrimaryKey == "" {
		return 0, fmt.Errorf("缺少预检查主键信息")
	}
	if !targetDB.Migrator().HasTable(mapping.TargetTable) {
		if len(mapping.FieldMapping) > 0 {
			return 0, fmt.Errorf("目标表不存在时暂不支持字段改名")
		}
		if err := createMySQLTableLike(sourceDB, targetDB, mapping.SourceTable, mapping.TargetTable); err != nil {
			return 0, err
		}
	}
	if err := s.ensureFrozenSourceColumns(mapping, sourceDB); err != nil {
		return 0, err
	}
	var checkpoint models.SyncCheckpoint
	err := s.systemDB.Where("task_table_id = ?", mapping.ID).First(&checkpoint).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return 0, err
	}
	if err == gorm.ErrRecordNotFound {
		log.Printf("任务 %d 表 %s 首次初始化，未找到全量检查点，将从头开始", task.ID, mapping.SourceTable)
	}
	if checkpoint.Completed {
		return 0, nil
	}
	// 目标表可能在任务两次运行之间通过 ALTER TABLE 增删字段。
	// 字段缓存只在单次表同步内复用；开始续跑/新跑前必须失效，避免一直使用旧结构。
	invalidateMySQLColumnNameCache(targetDB, mapping.TargetTable)
	checkpoint.TaskTableID = mapping.ID
	var sourceTotal int64
	if err := sourceDB.Table(mapping.SourceTable).Count(&sourceTotal).Error; err != nil {
		return 0, err
	}
	var shardCount int64
	if err := s.systemDB.Model(&models.SyncSnapshotShardCheckpoint{}).Where("task_table_id = ?", mapping.ID).Count(&shardCount).Error; err != nil {
		return 0, err
	}
	if shardCount == 0 && task.TruncateBeforeSync && mapping.CustomWhere == "" {
		if err := targetDB.Exec("TRUNCATE TABLE " + quoteMySQL(mapping.TargetTable)).Error; err != nil {
			return 0, fmt.Errorf("TRUNCATE 目标表 %s 失败: %w", mapping.TargetTable, err)
		}
		log.Printf("任务 %d 全量初始化前已清空目标表 %s", task.ID, mapping.TargetTable)
	}
	shards, err := s.ensureSnapshotShards(task, sourceDB, mapping, sourceTotal)
	if err != nil {
		return 0, err
	}
	processed := shardProcessedRows(shards)
	_ = updateTaskTableProgress(s.systemDB, mapping.ID, map[string]interface{}{"sync_state": "initializing", "snapshot_total": sourceTotal, "progress_message": "正在全量初始化"})
	var total atomic.Int64
	total.Store(processed)
	sem := make(chan struct{}, snapshotShardWorkers(task))
	errCh := make(chan error, len(shards))
	var wg sync.WaitGroup
	for i := range shards {
		shard := shards[i]
		if shard.Completed {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := s.syncSnapshotShard(task, mapping, sourceDB, targetDB, &shard, sourceTotal, &total); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return total.Load() - processed, err
		}
	}
	checkpoint.Completed = true
	checkpoint.CursorPrimaryKey = ""
	if err := saveCheckpoint(s.systemDB, &checkpoint); err != nil {
		return total.Load() - processed, err
	}
	if err := updateTaskTableProgress(s.systemDB, mapping.ID, map[string]interface{}{"sync_state": "snapshot_completed", "snapshot_processed": sourceTotal, "progress_percent": 100, "progress_message": "全量初始化完成"}); err != nil {
		return total.Load() - processed, err
	}
	if current, loadErr := s.GetTask(task.ID); loadErr == nil {
		s.RecordTaskEvent(current, "table_snapshot_completed", "snapshot", "success", "表全量初始化完成", fmt.Sprintf("%s：%d 行", mapping.SourceTable, sourceTotal), sourceTotal, 0)
	}
	return total.Load() - processed, nil
}

func updateTaskTableProgress(db *gorm.DB, tableID uint, updates map[string]interface{}) error {
	return db.Model(&models.SyncTaskTable{}).Where("id = ?", tableID).Updates(updates).Error
}

func (s *SyncService) syncSnapshotShard(task *models.SyncTask, mapping *models.SyncTaskTable, sourceDB, targetDB *gorm.DB, shard *models.SyncSnapshotShardCheckpoint, sourceTotal int64, total *atomic.Int64) error {
	for {
		var runtime struct{ RuntimeStatus string }
		if err := s.systemDB.Model(&models.SyncTask{}).Select("runtime_status").Where("id = ?", task.ID).Scan(&runtime).Error; err != nil {
			return err
		}
		if runtime.RuntimeStatus == "paused" {
			return ErrTaskPaused
		}
		batch, columns, lastPK, err := readMySQLShardBatch(task, mapping, sourceDB, shard)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			shard.Completed = true
			if err := saveShardCheckpoint(s.systemDB, shard); err != nil {
				return err
			}
			return nil
		}
		if err := writeMySQLBatch(targetDB, mapping, columns, batch); err != nil {
			return err
		}
		shard.CursorPrimaryKey = lastPK
		shard.ProcessedRows += int64(len(batch))
		if err := saveShardCheckpoint(s.systemDB, shard); err != nil {
			return err
		}
		processed := total.Add(int64(len(batch)))
		percent := float64(100)
		if sourceTotal > 0 {
			percent = float64(processed) * 100 / float64(sourceTotal)
			if percent > 100 {
				percent = 100
			}
		}
		if err := updateTaskTableProgress(s.systemDB, mapping.ID, map[string]interface{}{"sync_state": "initializing", "snapshot_processed": processed, "snapshot_total": sourceTotal, "progress_percent": percent, "progress_message": fmt.Sprintf("已初始化 %d / %d 行", processed, sourceTotal)}); err != nil {
			return err
		}
		// 每批更新速率和延迟
		elapsed := time.Since(task.CreatedAt).Seconds()
		speed := float64(0)
		if elapsed > 0 {
			speed = float64(processed) / elapsed
		}
		_ = s.systemDB.Model(&models.SyncTask{}).Where("id = ?", task.ID).Updates(map[string]interface{}{"rows_per_second": speed, "rows_processed": processed}).Error
	}
}

func (s *SyncService) ensureSnapshotShards(task *models.SyncTask, db *gorm.DB, mapping *models.SyncTaskTable, sourceTotal int64) ([]models.SyncSnapshotShardCheckpoint, error) {
	var shards []models.SyncSnapshotShardCheckpoint
	if err := s.systemDB.Where("task_table_id = ?", mapping.ID).Order("shard_index ASC").Find(&shards).Error; err != nil {
		return nil, err
	}
	if len(shards) > 0 {
		return shards, nil
	}
	shardCount := snapshotShardWorkers(task)
	if sourceTotal < int64(snapshotBatchSize(task)*2) {
		shardCount = 1
	} else if sourceTotal < int64(shardCount) {
		shardCount = int(sourceTotal)
	}
	if shardCount < 1 {
		shardCount = 1
	}
	bounds, err := snapshotShardBounds(db, mapping.SourceTable, mapping.SourcePrimaryKey, sourceTotal, shardCount)
	if err != nil {
		return nil, err
	}
	shards = make([]models.SyncSnapshotShardCheckpoint, shardCount)
	for i := 0; i < shardCount; i++ {
		lower := ""
		if i > 0 {
			lower = bounds[i-1]
		}
		upper := ""
		if i < len(bounds) {
			upper = bounds[i]
		}
		shards[i] = models.SyncSnapshotShardCheckpoint{TaskTableID: mapping.ID, ShardIndex: i, LowerBound: lower, UpperBound: upper}
	}
	if err := s.systemDB.Create(&shards).Error; err != nil {
		return nil, err
	}
	return shards, nil
}

func snapshotShardBounds(db *gorm.DB, table, pk string, sourceTotal int64, shardCount int) ([]string, error) {
	bounds := []string{}
	if shardCount <= 1 || sourceTotal <= 0 {
		return bounds, nil
	}
	for i := 1; i < shardCount; i++ {
		offset := sourceTotal * int64(i) / int64(shardCount)
		var value interface{}
		row := db.Raw("SELECT "+quoteMySQL(pk)+" FROM "+quoteMySQL(table)+" ORDER BY "+quoteMySQL(pk)+" LIMIT 1 OFFSET ?", offset).Row()
		if err := row.Scan(&value); err != nil {
			return nil, err
		}
		bounds = append(bounds, valueString(normalizeMySQLScannedValue(value)))
	}
	return bounds, nil
}

func shardProcessedRows(shards []models.SyncSnapshotShardCheckpoint) int64 {
	var total int64
	for _, shard := range shards {
		total += shard.ProcessedRows
	}
	return total
}

func readMySQLBatch(task *models.SyncTask, mapping *models.SyncTaskTable, db *gorm.DB, checkpoint *models.SyncCheckpoint) ([]map[string]interface{}, []string, string, string, error) {
	pk := quoteMySQL(mapping.SourcePrimaryKey)
	table := quoteMySQL(mapping.SourceTable)
	sourceColumns, err := selectableSourceColumns(task, mapping, db)
	if err != nil {
		return nil, nil, "", "", err
	}
	if len(sourceColumns) == 0 {
		return nil, nil, "", "", fmt.Errorf("没有可读取的同步字段")
	}
	selectList := make([]string, len(sourceColumns))
	for i, column := range sourceColumns {
		selectList[i] = quoteMySQL(column)
	}
	query := "SELECT " + strings.Join(selectList, ",") + " FROM " + table
	params := []interface{}{}
	if task.SyncType == "incremental" {
		cursor := quoteMySQL(mapping.IncrementalKey)
		if checkpoint.CursorValue != "" || checkpoint.CursorPrimaryKey != "" {
			query += " WHERE (" + cursor + " > ?) OR (" + cursor + " = ? AND " + pk + " > ?)"
			params = append(params, checkpoint.CursorValue, checkpoint.CursorValue, checkpoint.CursorPrimaryKey)
		}
		query += " ORDER BY " + cursor + ", " + pk
	} else {
		if checkpoint.CursorPrimaryKey != "" {
			query += " WHERE " + pk + " > ?"
			params = append(params, checkpoint.CursorPrimaryKey)
		}
		query += " ORDER BY " + pk
	}
	if mapping.CustomWhere != "" && !strings.Contains(query, "WHERE") {
		query += " WHERE (" + mapping.CustomWhere + ")"
	} else if mapping.CustomWhere != "" {
		query += " AND (" + mapping.CustomWhere + ")"
	}
	query += fmt.Sprintf(" LIMIT %d", snapshotBatchSize(task))
	rows, err := db.Raw(query, params...).Rows()
	if err != nil {
		return nil, nil, "", "", err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, "", "", err
	}
	batch := []map[string]interface{}{}
	lastCursor, lastPK := "", ""
	for rows.Next() {
		values, pointers := make([]interface{}, len(columns)), make([]interface{}, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, nil, "", "", err
		}
		row := map[string]interface{}{}
		for i, column := range columns {
			value := normalizeMySQLScannedValue(values[i])
			row[column] = value
			if column == mapping.SourcePrimaryKey {
				lastPK = valueString(value)
			}
			if task.SyncType == "incremental" && column == mapping.IncrementalKey {
				lastCursor = valueString(value)
			}
		}
		batch = append(batch, row)
	}
	return batch, columns, lastCursor, lastPK, rows.Err()
}

func readMySQLShardBatch(task *models.SyncTask, mapping *models.SyncTaskTable, db *gorm.DB, shard *models.SyncSnapshotShardCheckpoint) ([]map[string]interface{}, []string, string, error) {
	pk := quoteMySQL(mapping.SourcePrimaryKey)
	sourceColumns, err := selectableSourceColumns(task, mapping, db)
	if err != nil {
		return nil, nil, "", err
	}
	if len(sourceColumns) == 0 {
		return nil, nil, "", fmt.Errorf("没有可读取的同步字段")
	}
	selectList := make([]string, len(sourceColumns))
	for i, column := range sourceColumns {
		selectList[i] = quoteMySQL(column)
	}
	cursor := shard.CursorPrimaryKey
	if cursor == "" {
		cursor = shard.LowerBound
	}
	query := "SELECT " + strings.Join(selectList, ",") + " FROM " + quoteMySQL(mapping.SourceTable)
	params := []interface{}{}
	wheres := []string{}
	if cursor != "" {
		wheres = append(wheres, pk+" > ?")
		params = append(params, cursor)
	}
	if shard.UpperBound != "" {
		wheres = append(wheres, pk+" <= ?")
		params = append(params, shard.UpperBound)
	}
	if mapping.CustomWhere != "" {
		wheres = append(wheres, "("+mapping.CustomWhere+")")
	}
	if len(wheres) > 0 {
		query += " WHERE " + strings.Join(wheres, " AND ")
	}
	query += " ORDER BY " + pk + fmt.Sprintf(" LIMIT %d", snapshotBatchSize(task))
	rows, err := db.Raw(query, params...).Rows()
	if err != nil {
		return nil, nil, "", err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, "", err
	}
	batch := []map[string]interface{}{}
	lastPK := ""
	for rows.Next() {
		values, pointers := make([]interface{}, len(columns)), make([]interface{}, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, nil, "", err
		}
		row := map[string]interface{}{}
		for i, column := range columns {
			value := normalizeMySQLScannedValue(values[i])
			row[column] = value
			if column == mapping.SourcePrimaryKey {
				lastPK = valueString(value)
			}
		}
		batch = append(batch, row)
	}
	return batch, columns, lastPK, rows.Err()
}

func writeMySQLBatch(db *gorm.DB, mapping *models.SyncTaskTable, sourceColumns []string, batch []map[string]interface{}) error {
	return db.Transaction(func(tx *gorm.DB) error { return writeMySQLBatchTx(tx, mapping, sourceColumns, batch) })
}

func writeMySQLBatchTx(db *gorm.DB, mapping *models.SyncTaskTable, sourceColumns []string, batch []map[string]interface{}) error {
	pairs, err := syncColumnPairs(db, mapping, sourceColumns)
	if err != nil {
		return err
	}
	if len(pairs) == 0 {
		return fmt.Errorf("没有可写入的同步字段")
	}
	sourceColumns = make([]string, len(pairs))
	targetColumns := make([]string, len(pairs))
	for i, pair := range pairs {
		sourceColumns[i] = pair.source
		targetColumns[i] = pair.target
	}
	quoted := make([]string, len(targetColumns))
	for i, column := range targetColumns {
		quoted[i] = quoteMySQL(column)
	}
	maxRows := maxMySQLPlaceholders / len(targetColumns)
	if maxRows < 1 {
		maxRows = 1
	}
	for start := 0; start < len(batch); start += maxRows {
		end := start + maxRows
		if end > len(batch) {
			end = len(batch)
		}
		if err := execMySQLBatch(db, mapping, sourceColumns, targetColumns, quoted, batch[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func execMySQLBatch(db *gorm.DB, mapping *models.SyncTaskTable, sourceColumns, targetColumns, quoted []string, batch []map[string]interface{}) error {
	placeholders, args := buildMySQLInsertValues(sourceColumns, batch)
	expectedArgs := len(placeholders) * len(targetColumns)
	if len(args) != expectedArgs {
		return fmt.Errorf("写入列和值数量不一致: 目标列 %d，行数 %d，参数 %d", len(targetColumns), len(placeholders), len(args))
	}
	query := buildMySQLUpsertQuery(mapping.TargetTable, targetColumns, quoted, placeholders, mapping.TargetPrimaryKey)
	if err := db.Exec(query, args...).Error; err != nil {
		if len(batch) > 1 && strings.Contains(err.Error(), "1136") {
			return writeMySQLRowsOneByOne(db, mapping, sourceColumns, targetColumns, quoted, batch, err)
		}
		return fmt.Errorf("%w；写入字段数=%d，批次行数=%d，目标字段=%s，忽略源字段=%s", err, len(targetColumns), len(batch), strings.Join(targetColumns, ","), strings.Join([]string(mapping.IgnoredFields), ","))
	}
	return nil
}

func buildMySQLInsertValues(sourceColumns []string, batch []map[string]interface{}) ([]string, []interface{}) {
	rowPlaceholder := "(" + strings.TrimSuffix(strings.Repeat("?,", len(sourceColumns)), ",") + ")"
	placeholders := make([]string, 0, len(batch))
	args := make([]interface{}, 0, len(batch)*len(sourceColumns))
	for _, row := range batch {
		placeholders = append(placeholders, rowPlaceholder)
		for _, column := range sourceColumns {
			args = append(args, row[column])
		}
	}
	return placeholders, args
}

func buildMySQLUpsertQuery(targetTable string, targetColumns, quoted, placeholders []string, targetPrimaryKey string) string {
	updates := []string{}
	for _, column := range targetColumns {
		if column != targetPrimaryKey {
			q := quoteMySQL(column)
			updates = append(updates, q+"=VALUES("+q+")")
		}
	}
	if len(updates) == 0 {
		q := quoteMySQL(targetPrimaryKey)
		updates = append(updates, q+"=VALUES("+q+")")
	}
	return "INSERT INTO " + quoteMySQL(targetTable) + " (" + strings.Join(quoted, ",") + ") VALUES " + strings.Join(placeholders, ",") + " ON DUPLICATE KEY UPDATE " + strings.Join(updates, ",")
}

func writeMySQLRowsOneByOne(db *gorm.DB, mapping *models.SyncTaskTable, sourceColumns, targetColumns, quoted []string, batch []map[string]interface{}, batchErr error) error {
	for _, row := range batch {
		placeholders, args := buildMySQLInsertValues(sourceColumns, []map[string]interface{}{row})
		query := buildMySQLUpsertQuery(mapping.TargetTable, targetColumns, quoted, placeholders, mapping.TargetPrimaryKey)
		if err := db.Exec(query, args...).Error; err != nil {
			setErr := writeMySQLRowWithSetSyntax(db, mapping, sourceColumns, targetColumns, row)
			if setErr == nil {
				continue
			}
			return fmt.Errorf("%w；批量写入曾失败=%v；单行 VALUES 写入失败=%v；单行 SET 写入仍失败，主键=%v，写入字段数=%d，目标字段=%s，忽略源字段=%s。此时字段和值数量已经由 SET 语法规避，若仍为 1136，通常是目标表触发器、视图或目标端内部 INSERT 语句列数不匹配", setErr, batchErr, err, row[mapping.SourcePrimaryKey], len(targetColumns), strings.Join(targetColumns, ","), strings.Join([]string(mapping.IgnoredFields), ","))
		}
	}
	return nil
}

func writeMySQLRowWithSetSyntax(db *gorm.DB, mapping *models.SyncTaskTable, sourceColumns, targetColumns []string, row map[string]interface{}) error {
	assignments := make([]string, len(targetColumns))
	args := make([]interface{}, 0, len(targetColumns))
	for i, target := range targetColumns {
		assignments[i] = quoteMySQL(target) + "=?"
		args = append(args, row[sourceColumns[i]])
	}
	updates := []string{}
	for _, target := range targetColumns {
		if target != mapping.TargetPrimaryKey {
			q := quoteMySQL(target)
			updates = append(updates, q+"=VALUES("+q+")")
		}
	}
	if len(updates) == 0 {
		q := quoteMySQL(mapping.TargetPrimaryKey)
		updates = append(updates, q+"=VALUES("+q+")")
	}
	query := "INSERT INTO " + quoteMySQL(mapping.TargetTable) + " SET " + strings.Join(assignments, ",") + " ON DUPLICATE KEY UPDATE " + strings.Join(updates, ",")
	return db.Exec(query, args...).Error
}

func selectableSourceColumns(task *models.SyncTask, mapping *models.SyncTaskTable, db *gorm.DB) ([]string, error) {
	liveColumns, err := mysqlColumnNamesFromDB(db, mapping.SourceTable)
	if err != nil {
		return nil, err
	}
	columns, err := frozenSourceColumns(mapping, liveColumns)
	if err != nil {
		return nil, err
	}
	hasPK := false
	for _, column := range columns {
		if column == mapping.SourcePrimaryKey {
			hasPK = true
			break
		}
	}
	if !hasPK {
		return nil, fmt.Errorf("同步字段缺少主键列 %s", mapping.SourcePrimaryKey)
	}
	if task.SyncType == "incremental" && mapping.IncrementalKey != "" {
		hasCursor := false
		for _, column := range columns {
			if column == mapping.IncrementalKey {
				hasCursor = true
				break
			}
		}
		if !hasCursor {
			return nil, fmt.Errorf("同步字段缺少增量游标列 %s", mapping.IncrementalKey)
		}
	}
	return columns, nil
}

func (s *SyncService) ensureFrozenSourceColumns(mapping *models.SyncTaskTable, sourceDB *gorm.DB) error {
	if len(mapping.SourceColumns) > 0 {
		return nil
	}
	columns, err := mysqlColumnNamesFromDB(sourceDB, mapping.SourceTable)
	if err != nil {
		return fmt.Errorf("读取源表字段失败: %w", err)
	}
	mapping.SourceColumns = models.StringList(columns)
	if mapping.ID == 0 {
		return nil
	}
	if err := s.systemDB.Model(&models.SyncTaskTable{}).Where("id = ?", mapping.ID).Update("source_columns", mapping.SourceColumns).Error; err != nil {
		return fmt.Errorf("保存源字段白名单失败: %w", err)
	}
	return nil
}

func frozenSourceColumns(mapping *models.SyncTaskTable, liveColumns []string) ([]string, error) {
	if len(mapping.SourceColumns) == 0 {
		return syncSourceColumns(mapping, liveColumns), nil
	}
	liveSet := make(map[string]bool, len(liveColumns))
	for _, column := range liveColumns {
		liveSet[column] = true
	}
	ignored := make(map[string]bool, len(mapping.IgnoredFields))
	for _, column := range mapping.IgnoredFields {
		ignored[column] = true
	}
	columns := make([]string, 0, len(mapping.SourceColumns))
	for _, column := range mapping.SourceColumns {
		if ignored[column] {
			continue
		}
		if !liveSet[column] {
			// 源表字段被删除不应该打断整条同步链路：该字段已没有数据可同步，
			// 跳过即可。下次人工预检查时白名单会正式移除它。
			log.Printf("任务表 %s 的已保存字段 %s 在源表已删除，本次同步跳过该字段", mapping.SourceTable, column)
			continue
		}
		columns = append(columns, column)
	}
	return columns, nil
}

type syncColumnPair struct {
	source string
	target string
}

func syncColumnPairs(db *gorm.DB, mapping *models.SyncTaskTable, sourceColumns []string) ([]syncColumnPair, error) {
	targetColumns, err := cachedMySQLColumnNames(db, mapping.TargetTable)
	if err != nil {
		return nil, fmt.Errorf("读取目标表字段失败: %w", err)
	}
	pairs, missingTarget, missingSource, err := matchSyncColumnPairs(mapping, sourceColumns, targetColumns)
	if err != nil {
		return nil, err
	}
	if missingTarget == "" {
		return pairs, nil
	}

	// 外部 ALTER TABLE 不会通知当前进程。命中“目标字段缺失”时强制回源刷新一次，
	// 既能立即识别新增字段，也保留同一张表后续批次复用缓存的性能收益。
	invalidateMySQLColumnNameCache(db, mapping.TargetTable)
	targetColumns, err = cachedMySQLColumnNames(db, mapping.TargetTable)
	if err != nil {
		return nil, fmt.Errorf("刷新目标表字段失败: %w", err)
	}
	pairs, missingTarget, missingSource, err = matchSyncColumnPairs(mapping, sourceColumns, targetColumns)
	if err != nil {
		return nil, err
	}
	if missingTarget != "" {
		return nil, fmt.Errorf("目标表缺少字段 %s（源字段 %s）", missingTarget, missingSource)
	}
	return pairs, nil
}

func matchSyncColumnPairs(mapping *models.SyncTaskTable, sourceColumns, targetColumns []string) ([]syncColumnPair, string, string, error) {
	targetSet := map[string]bool{}
	for _, column := range targetColumns {
		targetSet[column] = true
	}
	pairs := []syncColumnPair{}
	seenTargets := map[string]string{}
	for _, source := range syncSourceColumns(mapping, sourceColumns) {
		target := mappedColumn(mapping.FieldMapping, source)
		if !targetSet[target] {
			return nil, target, source, nil
		}
		if previous, ok := seenTargets[target]; ok && previous != source {
			return nil, "", "", fmt.Errorf("多个源字段写入同一目标字段 %s: %s, %s", target, previous, source)
		}
		seenTargets[target] = source
		pairs = append(pairs, syncColumnPair{source: source, target: target})
	}
	return pairs, "", "", nil
}

func cachedMySQLColumnNames(db *gorm.DB, table string) ([]string, error) {
	key := mysqlColumnNameCacheKey(db, table)
	if cached, ok := mysqlColumnNameCache.Load(key); ok {
		return cached.([]string), nil
	}
	columns, err := mysqlColumnNamesFromDB(db, table)
	if err != nil {
		return nil, err
	}
	mysqlColumnNameCache.Store(key, columns)
	return columns, nil
}

func invalidateMySQLColumnNameCache(db *gorm.DB, table string) {
	mysqlColumnNameCache.Delete(mysqlColumnNameCacheKey(db, table))
}

func mysqlColumnNameCacheKey(db *gorm.DB, table string) string {
	// 缓存 key 用底层连接池 + 表名；事务中的 *gorm.DB 仍复用同一 *sql.DB。
	if sqlDB, err := db.DB(); err == nil {
		return fmt.Sprintf("%p:%s", sqlDB, table)
	}
	return table
}

func syncSourceColumns(mapping *models.SyncTaskTable, sourceColumns []string) []string {
	filtered := make([]string, 0, len(sourceColumns))
	ignored := map[string]bool{}
	for _, field := range mapping.IgnoredFields {
		ignored[field] = true
	}
	allowed := map[string]bool{}
	for _, field := range mapping.SourceColumns {
		allowed[field] = true
	}
	for _, column := range sourceColumns {
		if !ignored[column] && (len(allowed) == 0 || allowed[column]) {
			filtered = append(filtered, column)
		}
	}
	return filtered
}

func createMySQLTableLike(sourceDB, targetDB *gorm.DB, sourceTable, targetTable string) error {
	row := sourceDB.Raw("SHOW CREATE TABLE " + quoteMySQL(sourceTable)).Row()
	var tableName, ddl string
	if err := row.Scan(&tableName, &ddl); err != nil {
		return err
	}
	from := "CREATE TABLE `" + sourceTable + "`"
	to := "CREATE TABLE `" + targetTable + "`"
	if !strings.Contains(ddl, from) {
		return fmt.Errorf("无法解析源表建表语句")
	}
	return targetDB.Exec(strings.Replace(ddl, from, to, 1)).Error
}

func saveCheckpoint(db *gorm.DB, checkpoint *models.SyncCheckpoint) error {
	updates := map[string]interface{}{"cursor_value": checkpoint.CursorValue, "cursor_primary_key": checkpoint.CursorPrimaryKey, "completed": checkpoint.Completed}
	result := db.Model(&models.SyncCheckpoint{}).Where("task_table_id = ?", checkpoint.TaskTableID).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}
	if err := db.Create(checkpoint).Error; err != nil {
		return db.Model(&models.SyncCheckpoint{}).Where("task_table_id = ?", checkpoint.TaskTableID).Updates(updates).Error
	}
	return nil
}

func saveShardCheckpoint(db *gorm.DB, checkpoint *models.SyncSnapshotShardCheckpoint) error {
	updates := map[string]interface{}{"cursor_primary_key": checkpoint.CursorPrimaryKey, "processed_rows": checkpoint.ProcessedRows, "completed": checkpoint.Completed}
	result := db.Model(&models.SyncSnapshotShardCheckpoint{}).Where("task_table_id = ? AND shard_index = ?", checkpoint.TaskTableID, checkpoint.ShardIndex).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}
	if err := db.Create(checkpoint).Error; err != nil {
		return db.Model(&models.SyncSnapshotShardCheckpoint{}).Where("task_table_id = ? AND shard_index = ?", checkpoint.TaskTableID, checkpoint.ShardIndex).Updates(updates).Error
	}
	return nil
}

func quoteMySQL(identifier string) string {
	return "`" + strings.ReplaceAll(identifier, "`", "``") + "`"
}

func valueString(value interface{}) string {
	if bytes, ok := value.([]byte); ok {
		return string(bytes)
	}
	return fmt.Sprint(value)
}

func normalizeMySQLScannedValue(value interface{}) interface{} {
	if bytes, ok := value.([]byte); ok {
		return string(bytes)
	}
	return value
}
