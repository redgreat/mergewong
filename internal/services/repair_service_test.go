package services

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRepairDiffTypes(t *testing.T) {
	missing := repairDiffTypes(false)
	if len(missing) != 1 || missing[0] != "missing_target" {
		t.Fatalf("%v", missing)
	}
	both := repairDiffTypes(true)
	if len(both) != 2 || both[0] != "missing_target" || both[1] != "mismatch" {
		t.Fatalf("%v", both)
	}
}

func TestParseRepairTime(t *testing.T) {
	parsed, err := ParseRepairTime("2026-12-15 13:13:50")
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Hour() != 13 || parsed.Minute() != 13 || parsed.Second() != 50 {
		t.Fatalf("%s", parsed)
	}
	if _, err := ParseRepairTime("not-a-time"); err == nil {
		t.Fatal("非法时间应失败")
	}
	rfc, err := ParseRepairTime("2026-12-15T05:13:50Z")
	if err != nil {
		t.Fatal(err)
	}
	if rfc.UTC().Hour() != 5 {
		t.Fatalf("%s", rfc)
	}
}

func TestAppendRepairFiltersIncludesCustomWhere(t *testing.T) {
	from := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	wheres, params := appendRepairFilters(nil, nil, "updated_at", &from, &to, "tenant_id = 1")
	if len(wheres) != 3 || len(params) != 2 {
		t.Fatalf("wheres=%v params=%v", wheres, params)
	}
	if wheres[2] != "(tenant_id = 1)" {
		t.Fatalf("custom_where=%s", wheres[2])
	}
}

func TestRowsWithRangeMarkerQueryArgumentOrder(t *testing.T) {
	from := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	query, args := buildRowsByPKsWithRangeMarkerQuery("orders", "id", []string{"id", "name"}, []string{"7", "9"}, "updated_at", &from, &to)
	if len(args) != 4 {
		t.Fatalf("args=%v", args)
	}
	if args[0] != interface{}(from) || args[1] != interface{}(to) || args[2] != "7" || args[3] != "9" {
		t.Fatalf("参数顺序错误: %#v", args)
	}
	if !strings.Contains(query, "`updated_at` >= ? AND `updated_at` <= ?") || !strings.Contains(query, "`id` IN (?,?)") {
		t.Fatalf("query=%s", query)
	}
}

func TestRepairRowInRange(t *testing.T) {
	if !repairRowInRange(map[string]interface{}{}) {
		t.Fatal("没有标记时默认在范围内")
	}
	if !repairRowInRange(map[string]interface{}{"__repair_in_range": int64(1)}) {
		t.Fatal("int64 1 应在范围内")
	}
	if repairRowInRange(map[string]interface{}{"__repair_in_range": "0"}) {
		t.Fatal("0 不应在范围内")
	}
}

func TestAcquireTaskRunLockWait(t *testing.T) {
	taskID := uint(990000001)
	release, err := acquireTaskRunLock(taskID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	if _, err := acquireTaskRunLockWait(ctx, taskID); err == nil {
		t.Fatal("锁被占用时不应立刻获取成功")
	}
	cancel()
	release()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	waitRelease, err := acquireTaskRunLockWait(ctx, taskID)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	waitRelease()
}
