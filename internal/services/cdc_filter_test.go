package services

import (
	"testing"

	"github.com/redgreat/mergewong/internal/models"
)

func testCDCMapping(customWhere string) *models.SyncTaskTable {
	return &models.SyncTaskTable{
		ID:               1,
		TaskID:           1,
		SourceTable:      "orders",
		TargetTable:      "orders_dst",
		SourcePrimaryKey: "id",
		TargetPrimaryKey: "id",
		CustomWhere:      customWhere,
	}
}

func testUpsertOp(mapping *models.SyncTaskTable, id interface{}, val string) cdcOperation {
	return cdcOperation{
		kind:    "upsert",
		mapping: mapping,
		columns: []string{"id", "tenant_id", "val"},
		values:  []interface{}{id, int64(1), val},
	}
}

func testDeleteOp(mapping *models.SyncTaskTable, id interface{}) cdcOperation {
	return cdcOperation{
		kind:    "delete",
		mapping: mapping,
		columns: []string{"id", "tenant_id", "val"},
		values:  []interface{}{id, int64(1), "x"},
	}
}

func TestCDCOperationPK(t *testing.T) {
	mapping := testCDCMapping("")
	pk, err := cdcOperationPK(testUpsertOp(mapping, int64(42), "a"))
	if err != nil || pk != "42" {
		t.Fatalf("pk=%s err=%v", pk, err)
	}
	// 主键列缺失必须报错，不能静默跳过
	broken := cdcOperation{kind: "upsert", mapping: mapping, columns: []string{"tenant_id"}, values: []interface{}{int64(1)}}
	if _, err := cdcOperationPK(broken); err == nil {
		t.Fatal("缺少主键列应报错")
	}
}

func TestCompactCDCOperationsLastWriteWins(t *testing.T) {
	mapping := testCDCMapping("")
	// delete 后再 insert 同一主键：必须以 insert 收尾，否则目标行被错误删除
	ops := []cdcOperation{
		testDeleteOp(mapping, int64(1)),
		testUpsertOp(mapping, int64(1), "final"),
	}
	compacted, err := compactCDCOperations(ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(compacted) != 1 || compacted[0].kind != "upsert" {
		t.Fatalf("compacted=%v", compacted)
	}
	// upsert 后再 delete 同一主键：必须以 delete 收尾
	ops = []cdcOperation{
		testUpsertOp(mapping, int64(1), "v1"),
		testDeleteOp(mapping, int64(1)),
	}
	compacted, err = compactCDCOperations(ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(compacted) != 1 || compacted[0].kind != "delete" {
		t.Fatalf("compacted=%v", compacted)
	}
	// 多次 upsert 只保留最后一次的值
	ops = []cdcOperation{
		testUpsertOp(mapping, int64(1), "v1"),
		testUpsertOp(mapping, int64(1), "v2"),
		testUpsertOp(mapping, int64(2), "other"),
	}
	compacted, err = compactCDCOperations(ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(compacted) != 2 {
		t.Fatalf("compacted len=%d", len(compacted))
	}
	if compacted[0].values[2] != "v2" {
		t.Fatalf("应保留最后一次 upsert 的值, got %v", compacted[0].values[2])
	}
}

func TestDirectCDCRows(t *testing.T) {
	mapping := testCDCMapping("")
	ops := []cdcOperation{
		testUpsertOp(mapping, int64(1), "a"),
		testDeleteOp(mapping, int64(2)),
	}
	upserts, deletes, err := directCDCRows(ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(upserts) != 1 || upserts[0]["val"] != "a" {
		t.Fatalf("upserts=%v", upserts)
	}
	if len(deletes) != 1 {
		t.Fatalf("deletes=%v", deletes)
	}
}

func TestHasCustomWhere(t *testing.T) {
	if hasCustomWhere(testCDCMapping("")) {
		t.Fatal("空条件不应视为过滤表")
	}
	if hasCustomWhere(testCDCMapping("   ")) {
		t.Fatal("纯空白条件不应视为过滤表")
	}
	if !hasCustomWhere(testCDCMapping("tenant_id = 1")) {
		t.Fatal("有条件应视为过滤表")
	}
}
