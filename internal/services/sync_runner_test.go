package services

import (
	"testing"

	"github.com/redgreat/mergewong/internal/models"
)

func TestIsFullSnapshotTask(t *testing.T) {
	tables := []models.SyncTaskTable{{ID: 1}}
	tests := []struct {
		name string
		task models.SyncTask
		want bool
	}{
		{name: "全量任务带表映射", task: models.SyncTask{SyncType: "full", TaskTables: tables}, want: true},
		{name: "全量任务无表映射", task: models.SyncTask{SyncType: "full"}, want: false},
		{name: "CDC 任务", task: models.SyncTask{SyncType: "full_cdc", TaskTables: tables}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isFullSnapshotTask(&tt.task); got != tt.want {
				t.Fatalf("isFullSnapshotTask = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClassifyScheduledRun(t *testing.T) {
	tests := []struct {
		name string
		task *models.SyncTask
		want scheduledRunAction
	}{
		{name: "上一轮已完成仍然执行新一轮", task: &models.SyncTask{SyncType: "full", Status: 1, RuntimeStatus: "completed"}, want: scheduledRunExecute},
		{name: "上一轮失败下次调度重试", task: &models.SyncTask{SyncType: "full", Status: 1, RuntimeStatus: "failed"}, want: scheduledRunExecute},
		{name: "进程重启后残留 initializing 仍执行", task: &models.SyncTask{SyncType: "full", Status: 1, RuntimeStatus: "initializing"}, want: scheduledRunExecute},
		{name: "暂停任务跳过等待手动开始", task: &models.SyncTask{SyncType: "full", Status: 1, RuntimeStatus: "paused"}, want: scheduledRunSkipPaused},
		{name: "禁用任务跳过", task: &models.SyncTask{SyncType: "full", Status: 0, RuntimeStatus: "completed"}, want: scheduledRunSkipIrrelevant},
		{name: "CDC 任务不参与定时调度", task: &models.SyncTask{SyncType: "full_cdc", Status: 1}, want: scheduledRunSkipIrrelevant},
		{name: "空任务跳过", task: nil, want: scheduledRunSkipIrrelevant},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyScheduledRun(tt.task); got != tt.want {
				t.Fatalf("classifyScheduledRun = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMatchSyncColumnPairs(t *testing.T) {
	mapping := &models.SyncTaskTable{
		FieldMapping:  models.FieldMapping{"SourceName": "TargetName"},
		IgnoredFields: models.StringList{"IgnoredField"},
	}

	pairs, missingTarget, missingSource, err := matchSyncColumnPairs(
		mapping,
		[]string{"Id", "SourceName", "IgnoredField", "LatestTicketUnpauseTime"},
		[]string{"Id", "TargetName", "LatestTicketUnpauseTime"},
	)
	if err != nil {
		t.Fatalf("matchSyncColumnPairs returned error: %v", err)
	}
	if missingTarget != "" || missingSource != "" {
		t.Fatalf("unexpected missing column: target=%q source=%q", missingTarget, missingSource)
	}
	if len(pairs) != 3 {
		t.Fatalf("pair count = %d, want 3", len(pairs))
	}
	if pairs[1].source != "SourceName" || pairs[1].target != "TargetName" {
		t.Fatalf("field mapping was not applied: %+v", pairs[1])
	}
}

func TestMatchSyncColumnPairsReportsMissingTarget(t *testing.T) {
	mapping := &models.SyncTaskTable{}
	_, missingTarget, missingSource, err := matchSyncColumnPairs(
		mapping,
		[]string{"Id", "LatestTicketUnpauseTime"},
		[]string{"Id"},
	)
	if err != nil {
		t.Fatalf("matchSyncColumnPairs returned error: %v", err)
	}
	if missingTarget != "LatestTicketUnpauseTime" || missingSource != "LatestTicketUnpauseTime" {
		t.Fatalf("missing target/source = %q/%q", missingTarget, missingSource)
	}
}

func TestSyncSourceColumnsUsesFrozenWhitelist(t *testing.T) {
	mapping := &models.SyncTaskTable{
		SourceColumns: models.StringList{"Id", "SavedField"},
	}
	got := syncSourceColumns(mapping, []string{"Id", "SavedField", "NewField"})
	if len(got) != 2 || got[0] != "Id" || got[1] != "SavedField" {
		t.Fatalf("syncSourceColumns = %#v, want saved whitelist only", got)
	}
}

func TestFrozenSourceColumnsSkipsRemovedSavedField(t *testing.T) {
	// 源表删除字段不应打断整条同步链路：跳过该字段即可，
	// 等下次人工预检查时白名单才正式移除它。
	mapping := &models.SyncTaskTable{
		SourceColumns: models.StringList{"Id", "RemovedField", "Name"},
	}
	got, err := frozenSourceColumns(mapping, []string{"Id", "Name", "NewField"})
	if err != nil {
		t.Fatalf("frozenSourceColumns returned error: %v", err)
	}
	if len(got) != 2 || got[0] != "Id" || got[1] != "Name" {
		t.Fatalf("frozenSourceColumns = %#v, want [Id Name]", got)
	}
}

func TestFrozenSourceColumnsAllowsIgnoredSavedFieldToDisappear(t *testing.T) {
	mapping := &models.SyncTaskTable{
		SourceColumns: models.StringList{"Id", "IgnoredField"},
		IgnoredFields: models.StringList{"IgnoredField"},
	}
	got, err := frozenSourceColumns(mapping, []string{"Id", "NewField"})
	if err != nil {
		t.Fatalf("frozenSourceColumns returned error: %v", err)
	}
	if len(got) != 1 || got[0] != "Id" {
		t.Fatalf("frozenSourceColumns = %#v, want Id only", got)
	}
}

func TestSnapshotTuningTaskOverridesWin(t *testing.T) {
	task := &models.SyncTask{SyncBatchSize: 1500, SnapshotTableWorkers: 3, SnapshotShardWorkers: 6}
	tuning := currentSnapshotTuning(task)
	if tuning.batchSize != 1500 || tuning.tableWorkers != 3 || tuning.shardWorkers != 6 {
		t.Fatalf("任务级配置应优先于自动分层: %+v", tuning)
	}
}

func TestSnapshotTuningAutoDefaultsParallel(t *testing.T) {
	tuning := currentSnapshotTuning(&models.SyncTask{})
	if tuning.batchSize < 1000 {
		t.Fatalf("自动批大小不应低于 1000: %d", tuning.batchSize)
	}
	// 除 2C4G 以下的真正小机器外，自动模式必须保证多表并发和表内分片。
	// 本测试运行环境（开发机/CI）不会小于该规格。
	if tuning.tableWorkers < 2 || tuning.shardWorkers < 2 {
		t.Fatalf("自动分层应启用并行初始化: %+v", tuning)
	}
}

func TestSnapshotTuningEnvOverride(t *testing.T) {
	t.Setenv("MERGEWONG_SYNC_BATCH_SIZE", "777")
	t.Setenv("MERGEWONG_SNAPSHOT_TABLE_WORKERS", "5")
	tuning := currentSnapshotTuning(&models.SyncTask{})
	if tuning.batchSize != 777 || tuning.tableWorkers != 5 {
		t.Fatalf("环境变量应覆盖自动分层: %+v", tuning)
	}
	// 任务级配置比环境变量更具体，应继续优先
	task := &models.SyncTask{SyncBatchSize: 1500}
	if got := currentSnapshotTuning(task).batchSize; got != 1500 {
		t.Fatalf("任务级配置应优先于环境变量: %d", got)
	}
}
