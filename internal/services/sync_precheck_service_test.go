package services

import (
	"testing"

	"github.com/redgreat/mergewong/internal/models"
)

func targetSet(columns ...string) map[string]bool {
	set := map[string]bool{}
	for _, column := range columns {
		set[column] = true
	}
	return set
}

func TestPlanColumnSyncAdoptsNewColumnPresentInTarget(t *testing.T) {
	// 源表新增字段且目标表已有该列：重新预检查时才纳入同步
	mapping := &models.SyncTaskTable{}
	plan := planColumnSync(
		[]string{"Id", "Name", "NewField"},
		targetSet("Id", "Name", "NewField"),
		models.StringList{"Id", "Name"},
		mapping,
	)
	if len(plan.NewMissingTarget) != 0 || len(plan.FrozenMissingTarget) != 0 || len(plan.DroppedSource) != 0 {
		t.Fatalf("unexpected problems: %+v", plan)
	}
	if len(plan.Whitelist) != 3 {
		t.Fatalf("whitelist = %#v, want all 3 columns adopted", plan.Whitelist)
	}
}

func TestPlanColumnSyncExcludesNewColumnMissingInTarget(t *testing.T) {
	// 核心场景：表 50 个字段，源表加了 2 个，目标表没有。
	// 新字段只警告不进白名单，同步仍按原来的 50 个跑。
	live := []string{"Id", "Name"}
	for i := 0; i < 48; i++ {
		live = append(live, string(rune('a'+i%26))+string(rune('0'+i/26)))
	}
	live = append(live, "AttendCityCode", "AreaCode")
	target := targetSet(live[:50]...)
	mapping := &models.SyncTaskTable{}
	plan := planColumnSync(live, target, models.StringList(live[:50]), mapping)
	if len(plan.FrozenMissingTarget) != 0 {
		t.Fatalf("frozen missing should be empty: %+v", plan.FrozenMissingTarget)
	}
	if len(plan.NewMissingTarget) != 2 || plan.NewMissingTarget[0] != "AttendCityCode" || plan.NewMissingTarget[1] != "AreaCode" {
		t.Fatalf("NewMissingTarget = %#v", plan.NewMissingTarget)
	}
	if len(plan.Whitelist) != 50 {
		t.Fatalf("whitelist len = %d, want 50 (new columns excluded)", len(plan.Whitelist))
	}
}

func TestPlanColumnSyncFrozenColumnMissingInTargetIsError(t *testing.T) {
	// 正在同步的字段在目标表消失 = 链路真的断了，必须报错
	mapping := &models.SyncTaskTable{}
	plan := planColumnSync(
		[]string{"Id", "Name"},
		targetSet("Id"),
		models.StringList{"Id", "Name"},
		mapping,
	)
	if len(plan.FrozenMissingTarget) != 1 || plan.FrozenMissingTarget[0] != "Name" {
		t.Fatalf("FrozenMissingTarget = %#v, want [Name]", plan.FrozenMissingTarget)
	}
	if len(plan.NewMissingTarget) != 0 {
		t.Fatalf("NewMissingTarget should be empty: %#v", plan.NewMissingTarget)
	}
}

func TestPlanColumnSyncFirstValidationTreatsAllColumnsAsNew(t *testing.T) {
	// 首次预检查没有旧白名单，所有缺失字段都按"新增"降级为警告，
	// 保证编辑任务配置（白名单被重建清空）不会因源表加列而阻断。
	mapping := &models.SyncTaskTable{}
	plan := planColumnSync(
		[]string{"Id", "Name", "Extra"},
		targetSet("Id", "Name"),
		nil,
		mapping,
	)
	if len(plan.FrozenMissingTarget) != 0 {
		t.Fatalf("FrozenMissingTarget should be empty on first validation: %#v", plan.FrozenMissingTarget)
	}
	if len(plan.NewMissingTarget) != 1 || plan.NewMissingTarget[0] != "Extra" {
		t.Fatalf("NewMissingTarget = %#v, want [Extra]", plan.NewMissingTarget)
	}
	if len(plan.Whitelist) != 2 {
		t.Fatalf("whitelist len = %d, want 2", len(plan.Whitelist))
	}
}

func TestPlanColumnSyncDroppedSourceColumn(t *testing.T) {
	// 源表删除字段：从白名单消失，仅提示
	mapping := &models.SyncTaskTable{}
	plan := planColumnSync(
		[]string{"Id", "Name"},
		targetSet("Id", "Name", "Removed"),
		models.StringList{"Id", "Name", "Removed"},
		mapping,
	)
	if len(plan.DroppedSource) != 1 || plan.DroppedSource[0] != "Removed" {
		t.Fatalf("DroppedSource = %#v, want [Removed]", plan.DroppedSource)
	}
	for _, column := range plan.Whitelist {
		if column == "Removed" {
			t.Fatalf("whitelist should not contain dropped column: %#v", plan.Whitelist)
		}
	}
}

func TestPlanColumnSyncAppliesFieldMapping(t *testing.T) {
	// 字段映射后的目标名存在即可纳入同步
	mapping := &models.SyncTaskTable{
		FieldMapping: models.FieldMapping{"SourceName": "TargetName"},
	}
	plan := planColumnSync(
		[]string{"Id", "SourceName"},
		targetSet("Id", "TargetName"),
		models.StringList{"Id", "SourceName"},
		mapping,
	)
	if len(plan.FrozenMissingTarget) != 0 || len(plan.NewMissingTarget) != 0 {
		t.Fatalf("unexpected missing: %+v", plan)
	}
	if len(plan.Whitelist) != 2 {
		t.Fatalf("whitelist = %#v, want 2 columns", plan.Whitelist)
	}
}

func TestPlanColumnSyncIgnoredFieldStaysInWhitelist(t *testing.T) {
	// 忽略字段保留在白名单中（运行时再过滤），取消忽略时无需重新预检查
	mapping := &models.SyncTaskTable{
		IgnoredFields: models.StringList{"IgnoredCol"},
	}
	plan := planColumnSync(
		[]string{"Id", "IgnoredCol"},
		targetSet("Id"),
		models.StringList{"Id", "IgnoredCol"},
		mapping,
	)
	if len(plan.Whitelist) != 2 {
		t.Fatalf("whitelist = %#v, want ignored column retained", plan.Whitelist)
	}
	if len(plan.FrozenMissingTarget) != 0 {
		t.Fatalf("ignored column missing in target should not error: %#v", plan.FrozenMissingTarget)
	}
}
