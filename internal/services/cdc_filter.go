package services

import (
	"fmt"
	"log"
	"strings"

	"github.com/redgreat/mergewong/internal/models"
	"gorm.io/gorm"
)

// cdcFilterReadBatchSize 过滤表回源确认时单批 IN 查询的主键数量
const cdcFilterReadBatchSize = 500

// cdcDeleteBatchSize 目标端批量删除时单批 IN 的主键数量
const cdcDeleteBatchSize = 500

// cdcOperationPK 从行事件里提取源主键值（字符串形式）。
// 过滤表回源确认只需要主键，binlog_row_image 为 FULL/MINIMAL 时主键都在事件里。
func cdcOperationPK(op cdcOperation) (string, error) {
	pkIndex := -1
	for i, column := range op.columns {
		if column == op.mapping.SourcePrimaryKey {
			pkIndex = i
			break
		}
	}
	if pkIndex < 0 {
		return "", fmt.Errorf("表 %s 的 Binlog 事件缺少主键列 %s", op.mapping.SourceTable, op.mapping.SourcePrimaryKey)
	}
	if pkIndex >= len(op.values) {
		return "", fmt.Errorf("表 %s 的 Binlog 事件列数 %d 与值数 %d 不一致", op.mapping.SourceTable, len(op.columns), len(op.values))
	}
	return valueString(normalizeMySQLScannedValue(op.values[pkIndex])), nil
}

// compactCDCOperations 对同一同步表的一批操作按主键压缩：同一主键只保留最后一个操作。
// 事务内 delete-then-insert（如 REPLACE INTO）必须以后到的 insert 为准，
// 否则目标端会先写后删，把本应存在的行删掉。
func compactCDCOperations(ops []cdcOperation) ([]cdcOperation, error) {
	lastIndexByPK := map[string]int{}
	type entry struct {
		pk string
		op cdcOperation
	}
	entries := make([]entry, len(ops))
	for i, op := range ops {
		pk, err := cdcOperationPK(op)
		if err != nil {
			return nil, err
		}
		entries[i] = entry{pk: pk, op: op}
		lastIndexByPK[pk] = i
	}
	result := make([]cdcOperation, 0, len(entries))
	for i, e := range entries {
		if lastIndexByPK[e.pk] == i {
			result = append(result, e.op)
		}
	}
	return result, nil
}

// resolveFilteredCDCRows 过滤表的核心语义：不看事件值，按主键回源重读当前状态。
//
// 正确性论证：
//   - Binlog 事件在源事务 commit 后才产生，回源读到的状态必然不旧于事件本身；
//   - 同一 CDC 流内各事务串行处理，后处理的事务回源时间更晚，
//     写入目标的状态在因果序上单调前进、不会回退；
//   - 查到的行必然满足 custom_where（条件在 SQL 里），upsert 进目标；
//   - 查不到主键只有三种可能：源端已删除、更新后移出过滤范围、从未匹配，
//     三种情况目标端都不应有该行，delete 对后者是无害 no-op；
//   - upsert/delete 幂等，崩溃后重放同一事件结果一致。
func resolveFilteredCDCRows(sourceDB *gorm.DB, task *models.SyncTask, mapping *models.SyncTaskTable, ops []cdcOperation) ([]string, []map[string]interface{}, []interface{}, error) {
	columns, err := selectableSourceColumns(task, mapping, sourceDB)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("过滤表 %s 回源确认读取字段失败: %w", mapping.SourceTable, err)
	}
	pks := make([]string, 0, len(ops))
	seen := make(map[string]bool, len(ops))
	for _, op := range ops {
		pk, err := cdcOperationPK(op)
		if err != nil {
			return nil, nil, nil, err
		}
		if seen[pk] {
			continue
		}
		seen[pk] = true
		pks = append(pks, pk)
	}
	found := map[string]map[string]interface{}{}
	for start := 0; start < len(pks); start += cdcFilterReadBatchSize {
		end := start + cdcFilterReadBatchSize
		if end > len(pks) {
			end = len(pks)
		}
		rowsByPK, err := readRowsByPKsWithFilter(sourceDB, mapping.SourceTable, mapping.SourcePrimaryKey, columns, pks[start:end], "", nil, nil, mapping.CustomWhere)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("过滤表 %s 回源确认失败（custom_where 可能不是合法 SQL）: %w", mapping.SourceTable, err)
		}
		for pk, row := range rowsByPK {
			found[pk] = row
		}
	}
	upsertRows := make([]map[string]interface{}, 0, len(found))
	deletePKs := make([]interface{}, 0)
	for _, pk := range pks {
		if row, ok := found[pk]; ok {
			upsertRows = append(upsertRows, row)
		} else {
			deletePKs = append(deletePKs, pk)
		}
	}
	return columns, upsertRows, deletePKs, nil
}

// applyFilteredCDCGroup 应用过滤表的一批已压缩操作：回源确认后 upsert 命中行、删除未命中行
func applyFilteredCDCGroup(targetDB, sourceDB *gorm.DB, task *models.SyncTask, mapping *models.SyncTaskTable, ops []cdcOperation) (int, error) {
	columns, upsertRows, deletePKs, err := resolveFilteredCDCRows(sourceDB, task, mapping, ops)
	if err != nil {
		return 0, err
	}
	processed := 0
	if len(upsertRows) > 0 {
		if err := writeMySQLBatch(targetDB, mapping, columns, upsertRows); err != nil {
			return 0, err
		}
		processed += len(upsertRows)
	}
	if len(deletePKs) > 0 {
		if err := deleteMySQLRowsByPKs(targetDB, mapping.TargetTable, mapping.TargetPrimaryKey, deletePKs); err != nil {
			return processed, err
		}
		processed += len(deletePKs)
	}
	log.Printf("[CDC] 过滤表 %s 回源确认: task=%d 事件=%d upsert=%d delete=%d", mapping.SourceTable, task.ID, len(ops), len(upsertRows), len(deletePKs))
	return processed, nil
}

// deleteMySQLRowsByPKs 按目标主键批量删除，IN 分批避免单条删除的事务放大
func deleteMySQLRowsByPKs(db *gorm.DB, targetTable, targetPK string, pkValues []interface{}) error {
	if len(pkValues) == 0 {
		return nil
	}
	for start := 0; start < len(pkValues); start += cdcDeleteBatchSize {
		end := start + cdcDeleteBatchSize
		if end > len(pkValues) {
			end = len(pkValues)
		}
		chunk := pkValues[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		query := "DELETE FROM " + quoteMySQL(targetTable) + " WHERE " + quoteMySQL(targetPK) + " IN (" + placeholders + ")"
		if err := db.Exec(query, chunk...).Error; err != nil {
			return fmt.Errorf("删除目标表 %s 主键行失败: %w", targetTable, err)
		}
	}
	return nil
}

// directCDCRows 非过滤表保持原语义：直接使用事件值 upsert，delete 按主键删除。
// 输入必须是已压缩的操作列表。
func directCDCRows(ops []cdcOperation) ([]map[string]interface{}, []interface{}, error) {
	upsertRows := make([]map[string]interface{}, 0, len(ops))
	deletePKs := make([]interface{}, 0)
	for _, op := range ops {
		if op.kind == "delete" {
			pkIndex := -1
			for i, column := range op.columns {
				if column == op.mapping.SourcePrimaryKey {
					pkIndex = i
					break
				}
			}
			if pkIndex < 0 || pkIndex >= len(op.values) {
				return nil, nil, fmt.Errorf("表 %s 缺少主键列", op.mapping.SourceTable)
			}
			deletePKs = append(deletePKs, normalizeMySQLScannedValue(op.values[pkIndex]))
			continue
		}
		row := make(map[string]interface{}, len(op.columns))
		for i, column := range op.columns {
			if i < len(op.values) {
				row[column] = normalizeMySQLScannedValue(op.values[i])
			}
		}
		upsertRows = append(upsertRows, row)
	}
	return upsertRows, deletePKs, nil
}

// hasCustomWhere 判断同步表是否配置了过滤条件
func hasCustomWhere(mapping *models.SyncTaskTable) bool {
	return strings.TrimSpace(mapping.CustomWhere) != ""
}
