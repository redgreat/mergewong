<script>
  import { onMount } from "svelte";
  import { ArrowLeft, Database, Gauge, RefreshCw, RotateCw, ShieldAlert, Workflow, X, ChevronLeft, ChevronRight } from "@lucide/svelte";
  import { request } from "../api.js";
  export let task = {};
  export let token = "";
  export let canManage = false;
  export let onBack = () => {};
  export let onRefresh = () => {};
  const stateText = (state) => ({ pending:"等待初始化", initializing:"全量初始化", snapshot_completed:"全量完成", catching_up:"增量追数", active:"同步中", failed:"失败" }[state] || state || "等待初始化");
  const runtimeText = (state) => ({ pending:"待预检查", initializing:"全量初始化", catching_up:"增量追数", cdc_running:"增量同步中", paused:"暂停", stopped:"停止", completed:"完成", failed:"失败" }[state] || state);
  const jobText = (status) => ({ running:"执行中", canceling:"取消中", canceled:"已取消", success:"完成", failed:"失败" }[status] || status || "-");
  const jobTypeText = (type, job) => {
    if (type === "repair" && (job?.cutoff_time || job?.cutoff_from)) return "时间段补数";
    if (type === "repair") return "补数";
    if (type === "compare" && (job?.cutoff_time || job?.cutoff_from)) return "时间段对比";
    if (type === "compare") return "全量对比";
    return type;
  };
  const diffTypeText = (type) => ({ missing_target:"目标缺少", missing_source:"源端缺少", mismatch:"字段不一致" }[type] || type || "-");
  const durationText = (from, to) => {
    const diff = Math.floor((new Date(to) - new Date(from)) / 1000);
    if (diff <= 0) return "0 秒";
    if (diff < 60) return `${diff} 秒`;
    if (diff < 3600) return `${Math.floor(diff / 60)} 分 ${diff % 60} 秒`;
    if (diff < 86400) return `${Math.floor(diff / 3600)} 小时 ${Math.floor((diff % 3600) / 60)} 分`;
    return `${Math.floor(diff / 86400)} 天 ${Math.floor((diff % 86400) / 3600)} 小时`;
  };
  const delayText = (seconds=0) => {
    if (seconds <= 0) return "0 ms";
    if (seconds < 60) return `${(seconds * 1000).toLocaleString()} ms`;
    if (seconds < 3600) {
      const m = Math.floor(seconds / 60);
      const s = seconds % 60;
      return s > 0 ? `${m} 分 ${s} 秒` : `${m} 分钟`;
    }
    if (seconds < 86400) {
      const h = Math.floor(seconds / 3600);
      const m = Math.floor((seconds % 3600) / 60);
      return m > 0 ? `${h} 小时 ${m} 分` : `${h} 小时`;
    }
    const d = Math.floor(seconds / 86400);
    const h = Math.floor((seconds % 86400) / 3600);
    return h > 0 ? `${d} 天 ${h} 小时` : `${d} 天`;
  };
  const chartLeft = 46;
  const chartRight = 576;
  const chartTop = 20;
  const chartBottom = 126;
  const chartHeight = chartBottom - chartTop;
  const chartWidth = chartRight - chartLeft;
  let repairJobs = [];
  let repairDiffs = [];
  let repairError = "";
  let diffError = "";
  let diffJob = null;
  let diffPage = 1;
  let diffTotal = 0;
  const diffPageSize = 10;
  let metricPoints = [];
  let metricError = "";
  let metricFrom = "";
  let metricTo = "";
  let metricRange = "24h";
  let activeDelayIndex = null;
  let activeRowsIndex = null;
  let loadedMetricTaskId = 0;
  let repairBusy = false;
  let detailRefreshing = false;
  let showCancelConfirm = false;
  let pendingCancelJob = null;
  let showFullCompareConfirm = false;
  let showTimeCompareModal = false;
  let compareTimeFrom = "";
  let compareTimeTo = "";
  let timeCompareError = "";
  let showJobDetail = null;
  let progressDetail = null;
  let statusDetail = null;
  let nextRunTime = "";
  let nextRunError = "";
  let nextRunLoading = false;

  async function calculateNextRun() {
    if (task.schedule_type === "manual") return;
    nextRunLoading = true;
    nextRunTime = "";
    nextRunError = "";
    try {
      const result = await request("/api/sync/cron/next-run", {
        method: "POST",
        token,
        body: {
          schedule_type: task.schedule_type,
          cron_expression: task.cron_expression || "",
          interval_minutes: task.interval_minutes || 0
        }
      });
      if (result.error) {
        nextRunError = result.error;
      } else {
        nextRunTime = result.next_run;
      }
    } catch (err) {
      nextRunError = err.message;
    } finally {
      nextRunLoading = false;
    }
  }
  const jobDetailTablePageSize = 8;
  let repairActionsOpenId = null;
  let jobDetailTablePage = 1;
  // 查找任务表名
  $: taskTableMap = {};
  $: { const tables = task.task_tables || []; for (const t of tables) taskTableMap[t.id] = { source: t.source_table, target: t.target_table }; }
  // 按时间段补数弹窗配置
  let compareTables = [];
  let includeMismatches = false;
  let compareTablePage = 1;
  let compareTablePageSize = 10;
  let compareAllColumns = {};
  let compareTableIdCounter = 0;
	$: snapshotTotal = (task.task_tables || []).reduce((sum, table) => sum + Number(table.snapshot_total || 0), 0);
	$: snapshotProcessed = (task.task_tables || []).reduce((sum, table) => sum + Number(table.snapshot_processed || 0), 0);
	$: overallPercent = snapshotTotal > 0 ? Math.min(100, snapshotProcessed * 100 / snapshotTotal) : ((task.task_tables || []).every((table) => table.sync_state === "active") ? 100 : 0);
  $: runningJob = repairJobs.find((job) => job.status === "running" || job.status === "canceling");
  $: diffTotalPages = Math.max(1, Math.ceil(diffTotal / diffPageSize));
  $: maxDelay = Math.max(1, ...metricPoints.map((point) => Number(point.delay_seconds || 0)));
  $: maxRows = Math.max(1, ...metricPoints.map((point) => Number(point.total_rows || metricRowTotal(point))));
  $: delayPolyline = metricPoints.map((point, index) => `${chartX(index)},${chartY(Number(point.delay_seconds || 0), maxDelay)}`).join(" ");
  $: delayTicks = buildTicks(maxDelay, delayText);
  $: rowTicks = buildTicks(maxRows, (value) => `${compactNumber(value)} 行`);
  $: xAxisLabels = buildXAxisLabels(metricPoints);
  $: delayPoint = metricPoints[resolveActiveIndex(activeDelayIndex)] || null;
  $: rowsPoint = metricPoints[resolveActiveIndex(activeRowsIndex)] || null;
  $: if (task.id && token && loadedMetricTaskId !== task.id) {
    loadedMetricTaskId = task.id;
    setMetricRange("24h", false);
    loadMetrics();
  }
  $: if (task.schedule_type && task.schedule_type !== "manual" && token) calculateNextRun();
  function toLocalDateTimeInput(date) {
    const pad = (value) => String(value).padStart(2, "0");
    return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
  }
  function normalizeCutoffTime(value) {
    if (!value) return "";
    const normalized = value.replace("T", " ");
    return normalized.length === 16 ? `${normalized}:00` : normalized;
  }
  function setMetricRange(range, refresh = true) {
    metricRange = range;
    const now = new Date();
    const from = new Date(now);
    if (range === "7d") from.setDate(from.getDate() - 7);
    else if (range === "30d") from.setDate(from.getDate() - 30);
    else from.setHours(from.getHours() - 24);
    metricFrom = toLocalDateTimeInput(from);
    metricTo = toLocalDateTimeInput(now);
    if (refresh) loadMetrics();
  }
  async function loadMetrics() {
    if (!task.id || !token) return;
    try {
      metricPoints = await request(`/api/sync/tasks/${task.id}/metrics`, { token, params: { from: normalizeCutoffTime(metricFrom), to: normalizeCutoffTime(metricTo) } });
      activeDelayIndex = metricPoints.length > 0 ? metricPoints.length - 1 : null;
      activeRowsIndex = metricPoints.length > 0 ? metricPoints.length - 1 : null;
      metricError = "";
    } catch (err) {
      metricError = err.message;
      metricPoints = [];
      activeDelayIndex = null;
      activeRowsIndex = null;
    }
  }
  function chartX(index) {
    if (metricPoints.length <= 1) return chartLeft + chartWidth / 2;
    return chartLeft + (index * chartWidth) / (metricPoints.length - 1);
  }
  function chartY(value, max) {
    return chartBottom - (Number(value || 0) * chartHeight) / Math.max(1, Number(max || 0));
  }
  function metricRowTotal(point) {
    return Number(point.insert_rows || 0) + Number(point.update_rows || 0) + Number(point.delete_rows || 0) + Number(point.read_rows || 0);
  }
  function buildTicks(maxValue, formatter) {
    const max = Math.max(1, Number(maxValue || 0));
    const values = [max, Math.ceil(max / 2), 0];
    return [...new Set(values)].sort((a, b) => b - a).map((value) => ({ value, label: formatter(value) }));
  }
  function buildXAxisLabels(points) {
    if (!points?.length) return [];
    const candidates = [0, Math.floor((points.length - 1) / 2), points.length - 1];
    return [...new Set(candidates)].map((index) => ({ index, label: metricAxisTime(points[index]?.time) }));
  }
  function metricAxisTime(value) {
    if (!value) return "-";
    const date = new Date(value);
    return `${String(date.getMonth() + 1).padStart(2, "0")}/${String(date.getDate()).padStart(2, "0")} ${String(date.getHours()).padStart(2, "0")}:${String(date.getMinutes()).padStart(2, "0")}`;
  }
  function metricTime(value) {
    return value ? new Date(value).toLocaleString() : "-";
  }
  function compactNumber(value) {
    const num = Number(value || 0);
    if (num >= 1000000) return `${(num / 1000000).toFixed(1)}m`;
    if (num >= 1000) return `${(num / 1000).toFixed(1)}k`;
    return String(num);
  }
  function barWidth() {
    if (metricPoints.length <= 1) return 14;
    return Math.max(8, Math.min(18, chartWidth / Math.max(6, metricPoints.length * 2.6)));
  }
  function hitWidth() {
    if (metricPoints.length <= 1) return chartWidth;
    return Math.max(18, chartWidth / metricPoints.length);
  }
  function resolveActiveIndex(index) {
    if (metricPoints.length === 0) return -1;
    if (index === null || index === undefined) return metricPoints.length - 1;
    return Math.max(0, Math.min(metricPoints.length - 1, index));
  }
  function selectDelayPoint(index) {
    activeDelayIndex = index;
  }
  function selectRowsPoint(index) {
    activeRowsIndex = index;
  }
  function handleChartKeydown(event, selectPoint, index) {
    if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      selectPoint(index);
    }
  }
  async function refreshDetail(refreshMetrics = true) {
    if (detailRefreshing) return;
    detailRefreshing = true;
    try {
      await Promise.all([
        Promise.resolve(onRefresh()),
        loadRepairJobs(),
        refreshMetrics ? loadMetrics() : Promise.resolve()
      ]);
    } finally {
      detailRefreshing = false;
    }
  }
  function canRepairJob(job) {
    return canManage && job.job_type === "compare" && job.status === "success" && Number(job.diff_rows || 0) > 0;
  }
  async function loadRepairJobs() {
    if (!task.id || !token) return;
    try { repairJobs = await request(`/api/sync/tasks/${task.id}/repair/jobs`, { token }); repairError = ""; }
    catch (err) { repairError = err.message; }
  }
  function valueText(value) {
    if (value === null || value === undefined) return "NULL";
    if (typeof value === "object") return JSON.stringify(value);
    return String(value);
  }
  function changedFields(diff) {
    return (diff.fields || []).filter((field) => !field.equal);
  }
  async function openDiffs(job, page = 1) {
    if (!job || Number(job.diff_rows || 0) <= 0) return;
    diffJob = job;
    diffPage = page;
    try {
      const result = await request(`/api/sync/repair/jobs/${job.id}/diffs`, { token, params: { page, page_size: diffPageSize } });
      repairDiffs = result.data || [];
      diffTotal = result.total || 0;
      diffError = "";
    } catch (err) {
      diffError = err.message;
      repairDiffs = [];
      diffTotal = 0;
    }
  }
  function confirmFullCompare() {
    showFullCompareConfirm = true;
  }
  async function startFullCompare() {
    if (!task.id || repairBusy) return;
    showFullCompareConfirm = false;
    repairBusy = true;
    try {
      await request(`/api/sync/tasks/${task.id}/repair/compare`, { method: "POST", token, body: {} });
      await loadRepairJobs();
      onRefresh();
    } catch (err) { repairError = err.message; }
    finally { repairBusy = false; }
  }
  async function startRepair(job, withMismatches = false) {
    if (!job || repairBusy) return;
    repairBusy = true;
    try {
      await request(`/api/sync/tasks/${task.id}/repair/jobs/${job.id}/apply`, { method: "POST", token, body: { include_mismatches: !!withMismatches } });
      await loadRepairJobs();
      onRefresh();
    } catch (err) { repairError = err.message; }
    finally { repairBusy = false; }
  }
  function confirmCancel(job) {
    pendingCancelJob = job;
    showCancelConfirm = true;
  }
  async function doCancel() {
    if (!pendingCancelJob || repairBusy) return;
    repairBusy = true;
    showCancelConfirm = false;
    try {
      await request(`/api/sync/repair/jobs/${pendingCancelJob.id}/cancel`, { method: "POST", token });
      await loadRepairJobs();
      pendingCancelJob = null;
    } catch (err) { repairError = err.message; }
    finally { repairBusy = false; }
  }
  function repairTablePageCount() {
    return Math.max(1, Math.ceil(compareTables.length / compareTablePageSize));
  }
  $: repairTableTotalPages = repairTablePageCount();
  $: repairTablePageItems = compareTables.slice((compareTablePage - 1) * compareTablePageSize, compareTablePage * compareTablePageSize);

  function yesterdayLocalString() {
    const d = new Date();
    d.setDate(d.getDate() - 1);
    const y = d.getFullYear();
    const m = String(d.getMonth() + 1).padStart(2, "0");
    const day = String(d.getDate()).padStart(2, "0");
    const h = String(d.getHours()).padStart(2, "0");
    const min = String(d.getMinutes()).padStart(2, "0");
    const s = String(d.getSeconds()).padStart(2, "0");
    return `${y}-${m}-${day}T${h}:${min}:${s}`;
  }
  function nowLocalString() {
    const d = new Date();
    const y = d.getFullYear();
    const m = String(d.getMonth() + 1).padStart(2, "0");
    const day = String(d.getDate()).padStart(2, "0");
    const h = String(d.getHours()).padStart(2, "0");
    const min = String(d.getMinutes()).padStart(2, "0");
    const s = String(d.getSeconds()).padStart(2, "0");
    return `${y}-${m}-${day}T${h}:${min}:${s}`;
  }
  async function openTimeCompare() {
    if (!task.id || repairBusy) return;
    repairBusy = true;
    try {
      const tables = task.task_tables || [];
      const items = [];
      for (let i = 0; i < tables.length; i++) {
        const t = tables[i];
        items.push({ index: i, source_table: t.source_table, target_table: t.target_table, task_table_id: t.id, included: true, cutoffColumn: "", allColumns: [], loadingColumns: false, colsLoaded: false });
      }
      compareTables = items;
      compareTablePage = 1;
      compareTimeFrom = yesterdayLocalString();
      compareTimeTo = nowLocalString();
      includeMismatches = false;
      timeCompareError = "";
      showTimeCompareModal = true;
      repairBusy = false;
      // preload columns for all tables so rows that are pre-checked have their dropdown ready
      for (const item of items) {
        if (!item.colsLoaded && !item.loadingColumns) {
          loadCompareTableColumns(item);
        }
      }
    } catch (err) { repairError = err.message; repairBusy = false; }
  }

  // 加载指定表的时间字段
  async function loadCompareTableColumns(tableItem) {
    if (!task.id || tableItem.loadingColumns || tableItem.colsLoaded) return;
    tableItem.loadingColumns = true;
    // force Svelte to pick up the loading state
    compareTables = compareTables;
    try {
      const connName = task.source_db;
      const schema = await request(`/api/db/${encodeURIComponent(connName)}/table/${encodeURIComponent(tableItem.source_table)}/schema`, { token });
      const columns = schema.columns || schema || [];
      const cols = columns.filter(c => {
        const t = (c.type || c.DATA_TYPE || "").toLowerCase();
        const n = (c.name || c.Field || c.COLUMN_NAME || "").toLowerCase();
        return t.includes("time") || t.includes("date") || t.includes("timestamp") || n.includes("time") || n.includes("date");
      }).map(c => c.name || c.Field || c.COLUMN_NAME || "");
      tableItem.allColumns = cols;
      if (cols.length > 0) tableItem.cutoffColumn = cols[0];
      tableItem.colsLoaded = true;
    } catch (err) { /* ignore */ }
    finally {
      tableItem.loadingColumns = false;
      compareTables = compareTables;
    }
  }

  // 翻页时自动加载可见表的时间字段
  $: if (showTimeCompareModal && repairTablePageItems.length > 0) {
    for (const item of repairTablePageItems) {
      if (!item.colsLoaded && !item.loadingColumns) {
        loadCompareTableColumns(item);
      }
    }
  }

  function validateTimeRange(from, to) {
    if (!from || !to) return "请填写开始和结束时间";
    const fd = new Date(from);
    const td = new Date(to);
    const now = new Date();
    if (isNaN(fd.getTime()) || isNaN(td.getTime())) return "时间格式无效";
    if (fd >= td) return "开始时间必须早于结束时间";
    if (fd > now || td > now) return "时间不能大于当前时间";
    return "";
  }
  async function startTimeCompare() {
    if (!task.id || repairBusy) return;
    // 前端验证
    const errMsg = validateTimeRange(compareTimeFrom, compareTimeTo);
    if (errMsg) {
      timeCompareError = errMsg;
      return;
    }
    const included = compareTables.filter(t => t.included && t.cutoffColumn);
    if (included.length === 0) {
      timeCompareError = "请至少选择一张参与对比的表并选择时间字段";
      return;
    }
    repairBusy = true;
    showTimeCompareModal = false;
    try {
      const tableCutoffs = {};
      for (const item of included) {
        tableCutoffs[item.task_table_id] = item.cutoffColumn;
      }
      const from = new Date(compareTimeFrom);
      const to = new Date(compareTimeTo);
      const body = { table_cutoffs: tableCutoffs, cutoff_time: to.toISOString(), cutoff_from: from.toISOString(), auto_apply: true, include_mismatches: includeMismatches };
      await request(`/api/sync/tasks/${task.id}/repair/compare`, { method: "POST", token, body });
      await loadRepairJobs();
      onRefresh();
    } catch (err) { repairError = err.message; }
    finally { repairBusy = false; }
  }
	onMount(() => {
    loadRepairJobs();
    loadMetrics();
    const timer = setInterval(() => {
      if (runningJob) loadRepairJobs();
    }, 3000);
    return () => clearInterval(timer);
  });

  function handleOutsideClick(event) {
    if (repairActionsOpenId != null && !event.target.closest('.actions-dropdown')) {
      repairActionsOpenId = null;
    }
  }
</script>

<svelte:window on:click={handleOutsideClick} />

<section class="task-detail-page">
  <div class="detail-heading"><div><button class="ghost icon-text" on:click={onBack}><ArrowLeft size={16}/>返回任务</button><h2>{task.name}</h2><p>{task.source_db} → {task.target_db}</p></div><button class="ghost icon-text" on:click={() => refreshDetail(true)}><RefreshCw size={15}/>刷新</button></div>
  <div class="metric-grid">
    <div class="metric-card"><span><Workflow size={16}/>运行状态</span><strong>{runtimeText(task.runtime_status)}</strong>{#if task.last_run_message}<button type="button" class="metric-message-link" title={task.last_run_message} on:click={() => (statusDetail = task.last_run_message)}>{task.last_run_message}</button>{:else}<small>-</small>{/if}</div>
    <div class="metric-card"><span><Gauge size={16}/>同步速率</span><strong>{(task.rows_per_second || 0).toFixed(1)}</strong><small>行/秒</small></div>
			<div class="metric-card"><span><Database size={16}/>全量初始化进度</span><strong>{overallPercent.toFixed(1)}%</strong><small>{snapshotProcessed} / {snapshotTotal} 行</small></div>
		    {#if task.sync_type === "full"}
		      <div class="metric-card"><span>总计耗时</span><strong>{task.phase_started_at ? durationText(task.phase_started_at, task.last_success_at || new Date()) : "-"}</strong><small>{task.runtime_status === "completed" || task.runtime_status === "failed" ? "已结束" : "进行中"}</small></div>
		    {:else}
		      <div class="metric-card"><span><Gauge size={16}/>同步延迟</span><strong>{delayText(task.delay_seconds)}</strong><small>{(task.rows_per_second || 0).toFixed(1)} 行/秒</small></div>
		    {/if}
		  </div>
  {#if task.sync_type !== "full"}
  <section class="workspace-panel detail-section trend-section">
    <div class="card-header">
      <div><h2>运行趋势</h2><p>保留最近 30 天的同步延迟、读取和增改删行数。</p></div>
      {#if task.sync_type !== "full"}
        <div class="header-actions metric-range-actions">
          <button class:active-filter={metricRange === "24h"} class="ghost" on:click={() => setMetricRange("24h")}>24小时</button>
          <button class:active-filter={metricRange === "7d"} class="ghost" on:click={() => setMetricRange("7d")}>7天</button>
          <button class:active-filter={metricRange === "30d"} class="ghost" on:click={() => setMetricRange("30d")}>30天</button>
          <button class="ghost icon-text" on:click={loadMetrics}><RefreshCw size={15}/>查询</button>
        </div>
      {/if}
    </div>
    {#if metricError}
      <div class="inline-error">{metricError}</div>
    {:else if metricPoints.length === 0}
      <div class="empty-state trend-empty"><strong>暂无历史指标</strong><p>增量同步产生新事务后，会按分钟写入趋势数据。</p></div>
    {:else}
      <div class="trend-grid">
        <div class="trend-card">
          <div class="trend-card-head"><strong>同步延迟</strong><span>峰值 {delayText(maxDelay)}</span></div>
          {#if delayPoint}
            <div class="trend-inspector"><span>{metricTime(delayPoint.time)}</span><span>延迟 {delayText(delayPoint.delay_seconds)}</span><span>速率 {(Number(delayPoint.rows_per_second || 0)).toFixed(1)} 行/秒</span></div>
          {/if}
          <svg viewBox="0 0 600 160" class="trend-chart" role="img" aria-label="同步延迟趋势">
            {#each delayTicks as tick}
              <line class="grid-line" x1={chartLeft} y1={chartY(tick.value, maxDelay)} x2={chartRight} y2={chartY(tick.value, maxDelay)} />
              <text class="axis-label" x={chartLeft - 8} y={chartY(tick.value, maxDelay) + 4} text-anchor="end">{tick.label}</text>
            {/each}
            <line x1={chartLeft} y1={chartBottom} x2={chartRight} y2={chartBottom} />
            <line x1={chartLeft} y1={chartTop} x2={chartLeft} y2={chartBottom} />
            <polyline points={delayPolyline} />
            {#each metricPoints as point, index}
              <circle class:active-point={index === resolveActiveIndex(activeDelayIndex)} class="trend-point" cx={chartX(index)} cy={chartY(Number(point.delay_seconds || 0), maxDelay)} r="4" />
              <rect class="trend-hit" x={chartX(index) - hitWidth() / 2} y={chartTop} width={hitWidth()} height={chartBottom - chartTop + 16} role="button" tabindex="0" aria-label={`查看 ${metricTime(point.time)} 的延迟详情`} on:mouseenter={() => selectDelayPoint(index)} on:click={() => selectDelayPoint(index)} on:keydown={(event) => handleChartKeydown(event, selectDelayPoint, index)} />
            {/each}
            {#each xAxisLabels as label}
              <text class="axis-label axis-time" x={chartX(label.index)} y="150" text-anchor="middle">{label.label}</text>
            {/each}
          </svg>
        </div>
        <div class="trend-card">
          <div class="trend-card-head"><strong>行数变化</strong><span>峰值 {compactNumber(maxRows)} 行</span></div>
          {#if rowsPoint}
            <div class="trend-inspector rows-inspector"><span>{metricTime(rowsPoint.time)}</span><span>总计 {compactNumber(rowsPoint.total_rows || metricRowTotal(rowsPoint))} 行</span><span>读取 {compactNumber(rowsPoint.read_rows)} 行</span><span>新增 {compactNumber(rowsPoint.insert_rows)} 行</span><span>更新 {compactNumber(rowsPoint.update_rows)} 行</span><span>删除 {compactNumber(rowsPoint.delete_rows)} 行</span></div>
          {/if}
          <svg viewBox="0 0 600 160" class="trend-chart bar-chart" role="img" aria-label="增改删读取行数">
            {#each rowTicks as tick}
              <line class="grid-line" x1={chartLeft} y1={chartY(tick.value, maxRows)} x2={chartRight} y2={chartY(tick.value, maxRows)} />
              <text class="axis-label" x={chartLeft - 8} y={chartY(tick.value, maxRows) + 4} text-anchor="end">{tick.label}</text>
            {/each}
            <line x1={chartLeft} y1={chartBottom} x2={chartRight} y2={chartBottom} />
            <line x1={chartLeft} y1={chartTop} x2={chartLeft} y2={chartBottom} />
            {#each metricPoints as point, index}
              {@const total = Number(point.total_rows || metricRowTotal(point))}
              {@const x = chartX(index) - barWidth() / 2}
              {@const readH = (Number(point.read_rows || 0) * chartHeight) / maxRows}
              {@const insertH = (Number(point.insert_rows || 0) * chartHeight) / maxRows}
              {@const updateH = (Number(point.update_rows || 0) * chartHeight) / maxRows}
              {@const deleteH = (Number(point.delete_rows || 0) * chartHeight) / maxRows}
              {#if total > 0}
                <rect class:active-bar={index === resolveActiveIndex(activeRowsIndex)} class="read" x={x} y={chartBottom - readH} width={barWidth()} height={readH} />
                <rect class:active-bar={index === resolveActiveIndex(activeRowsIndex)} class="insert" x={x} y={chartBottom - readH - insertH} width={barWidth()} height={insertH} />
                <rect class:active-bar={index === resolveActiveIndex(activeRowsIndex)} class="update" x={x} y={chartBottom - readH - insertH - updateH} width={barWidth()} height={updateH} />
                <rect class:active-bar={index === resolveActiveIndex(activeRowsIndex)} class="delete" x={x} y={chartBottom - readH - insertH - updateH - deleteH} width={barWidth()} height={deleteH} />
              {/if}
              <rect class="trend-hit" x={chartX(index) - hitWidth() / 2} y={chartTop} width={hitWidth()} height={chartBottom - chartTop + 16} role="button" tabindex="0" aria-label={`查看 ${metricTime(point.time)} 的行数详情`} on:mouseenter={() => selectRowsPoint(index)} on:click={() => selectRowsPoint(index)} on:keydown={(event) => handleChartKeydown(event, selectRowsPoint, index)} />
            {/each}
            {#each xAxisLabels as label}
              <text class="axis-label axis-time" x={chartX(label.index)} y="150" text-anchor="middle">{label.label}</text>
            {/each}
          </svg>
          <div class="trend-legend"><span class="read">读取</span><span class="insert">新增</span><span class="update">更新</span><span class="delete">删除</span></div>
        </div>
      </div>
      <div class="trend-foot">范围：{metricTime(metricPoints[0]?.time)} 至 {metricTime(metricPoints[metricPoints.length - 1]?.time)}</div>
    {/if}
  </section>
  {/if}
  <section class="workspace-panel detail-section"><div class="card-header"><div><h2>同步进度</h2></div></div>
    <table class="data-table"><thead><tr><th>源表</th><th>目标表</th><th>阶段</th><th>初始化进度</th><th>已初始化 / 总行数</th><th>说明</th></tr></thead><tbody>
      {#each task.task_tables || [] as table}<tr><td>{table.source_table}</td><td>{table.target_table}</td><td><span class={`pill ${table.sync_state === "failed" ? "danger" : table.sync_state === "active" ? "success" : "muted"}`}>{stateText(table.sync_state)}</span></td><td><div class="progress-cell"><div class="progress-track"><span style={`width:${Math.min(100, table.progress_percent || 0)}%`}></span></div><strong>{(table.progress_percent || 0).toFixed(1)}%</strong></div></td><td>{table.snapshot_processed || 0} / {table.snapshot_total || 0}</td><td class="progress-message-cell">{#if table.progress_message}<button type="button" class="progress-message-link" title={table.progress_message} on:click={() => { progressDetail = { source: table.source_table, target: table.target_table, message: table.progress_message }; }}>{table.progress_message}</button>{:else}-{/if}</td></tr>{/each}
    </tbody></table>
  </section>
  <section class="workspace-panel detail-section"><div class="card-header"><div><h2>同步信息</h2></div></div><div class="detail-info-grid"><div><span>同步类型</span><strong>{task.sync_type === "full_cdc" ? "全量 + CDC" : task.sync_type === "cdc" ? "Binlog CDC" : "全量"}</strong></div><div><span>{task.sync_type === "full" ? "开始时间" : "当前阶段开始"}</span><strong>{task.phase_started_at ? new Date(task.phase_started_at).toLocaleString() : "-"}</strong></div><div><span>{task.sync_type === "full" ? "结束时间" : "最近成功"}</span><strong>{task.last_success_at ? new Date(task.last_success_at).toLocaleString() : "-"}</strong></div><div><span>{task.sync_type === "full" ? "总计耗时" : "花费时间"}</span><strong>{task.phase_started_at ? durationText(task.phase_started_at, task.last_success_at || new Date()) : "-"}</strong></div><div><span>预警发送群</span><strong>{task.alert_channel?.name || "未配置"}</strong></div><div><span>批大小</span><strong>{task.sync_batch_size > 0 ? task.sync_batch_size + " 行" : "默认 1000 行"}</strong></div><div><span>表并发</span><strong>{task.snapshot_table_workers > 0 ? task.snapshot_table_workers : "自动"}</strong></div><div><span>分片并发</span><strong>{task.snapshot_shard_workers > 0 ? task.snapshot_shard_workers : "自动"}</strong></div></div></section>
  {#if task.sync_type === "full"}
  <section class="workspace-panel detail-section"><div class="card-header"><div><h2>定时任务</h2></div></div><div class="detail-info-grid"><div><span>调度方式</span><strong>{task.schedule_type === "interval" ? "按间隔" : task.schedule_type === "cron" ? "Cron 表达式" : "手动触发"}</strong></div><div><span>间隔分钟</span><strong>{task.schedule_type === "interval" && task.interval_minutes > 0 ? task.interval_minutes + " 分钟" : "-"}</strong></div><div><span>Cron 表达式</span><strong>{task.schedule_type === "cron" && task.cron_expression ? task.cron_expression : "-"}</strong></div>{#if task.schedule_type === "cron" || task.schedule_type === "interval"}<div><span>下次运行时间</span><strong>{nextRunLoading ? "计算中..." : nextRunTime}{#if nextRunError}<span class="next-run-error">{nextRunError}</span>{/if}</strong></div>{/if}</div></section>
  {/if}
  {#if task.sync_type !== "full"}
  <section class="workspace-panel detail-section">
    <div class="card-header">
      <div><h2>数据修复</h2><p>按时间段补数会找出目标缺少的行并写入。全量对比只查询差异，确认后再补。</p></div>
      {#if canManage}
        <div class="header-actions">
          <button class="ghost icon-text" disabled={repairBusy || !!runningJob} on:click={confirmFullCompare}><ShieldAlert size={15}/>全量对比</button>
          <button class="ghost icon-text" disabled={repairBusy || !!runningJob} on:click={openTimeCompare}><RefreshCw size={15}/>按时间段补数</button>
        </div>
      {/if}
    </div>

    {#if repairError}<div class="inline-error">{repairError}</div>{/if}
    <table class="data-table repair-table">
      <thead><tr><th>类型</th><th>状态</th><th>进度</th><th>差异</th><th>已补数</th><th>说明</th><th>开始时间</th>{#if canManage}<th>操作</th>{/if}</tr></thead>
      <tbody>
        {#if repairJobs.length === 0}<tr class="empty-row repair-empty-row"><td colspan={canManage ? 8 : 7}><div class="empty-state repair-empty"><span class="empty-icon"><ShieldAlert size={24} /></span><strong>暂无数据修复任务</strong><p>按时间段补数会直接写入目标缺少的行。全量对比只查出差异。</p></div></td></tr>{/if}
        {#each repairJobs as job}
          <tr>
            <td>{jobTypeText(job.job_type, job)}</td>
            <td><span class={`pill ${job.status === "failed" ? "danger" : job.status === "success" ? "success" : "muted"}`}>{jobText(job.status)}</span></td>
            <td>{(job.progress_percent || 0).toFixed(1)}%</td>
            <td>{#if Number(job.diff_rows || 0) > 0}<button class="link-button" on:click={() => openDiffs(job)}>{job.diff_rows}</button>{:else}0{/if}</td>
            <td>{job.repaired_rows || 0}</td>
            <td>{job.error_detail || job.message || "-"}{#if job.cutoff_from || job.cutoff_time}<span class="cell-sub">{job.cutoff_from ? new Date(job.cutoff_from).toLocaleString() : "不限"} 至 {job.cutoff_time ? new Date(job.cutoff_time).toLocaleString() : "不限"}</span>{/if}</td>
            <td>{job.started_at ? new Date(job.started_at).toLocaleString() : "-"}</td>
            {#if canManage}
              <td class="actions-cell repair-actions">
                {#if canRepairJob(job)}
                  <button class="ghost" disabled={repairBusy || !!runningJob} on:click={() => startRepair(job, false)}>补缺少的行</button>
                {/if}
                {#if (job.cutoff_from || job.cutoff_time) || canRepairJob(job) || job.status === "running" || job.status === "canceling"}
                  <div class="actions-dropdown" class:open={repairActionsOpenId === job.id}>
                    <button class="ghost icon-text" on:click|stopPropagation={() => repairActionsOpenId = repairActionsOpenId === job.id ? null : job.id}>…</button>
                    {#if repairActionsOpenId === job.id}
                      <div class="dropdown-menu">
                        {#if job.cutoff_from || job.cutoff_time}<button on:click={() => { showJobDetail = job; repairActionsOpenId = null; }}>详情</button>{/if}
                        {#if canRepairJob(job)}<button disabled={repairBusy || !!runningJob} on:click={() => { repairActionsOpenId = null; startRepair(job, true); }}>同时覆盖不一致</button>{/if}
                        {#if job.status === "running" || job.status === "canceling"}<button disabled={repairBusy} on:click={() => { repairActionsOpenId = null; confirmCancel(job); }}>取消</button>{/if}
                      </div>
                    {/if}
                  </div>
                {:else if !canRepairJob(job)}-{/if}
              </td>
            {/if}
          </tr>
        {/each}
      </tbody>
    </table>
  </section>
  {/if}
</section>

{#if showCancelConfirm && pendingCancelJob}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => { showCancelConfirm = false; pendingCancelJob = null; }}></button>
    <div class="modal confirm-modal confirm-compare-modal">
      <div class="confirm-compare-body">
        <h3>确认取消</h3>
        <p>当前 {pendingCancelJob.job_type === "compare" ? "对比" : "补数"} 任务正在执行，取消后发现的差异仍可查看。</p>
      </div>
      <div class="confirm-compare-footer">
        <button class="ghost" on:click={() => { showCancelConfirm = false; pendingCancelJob = null; }}>返回</button>
        <button class="primary" on:click={doCancel}>确认取消</button>
      </div>
    </div>
  </div>
{/if}

{#if showFullCompareConfirm}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => { showFullCompareConfirm = false; }}></button>
    <div class="modal confirm-modal confirm-compare-modal">
      <div class="confirm-compare-body">
        <h3>确认全量对比</h3>
        <p>将对所有同步表逐行比对源端和目标端数据。</p>
        <p class="confirm-compare-warn">表数据量大时可能耗时较长；对比只读不写，但同步中的数据可能继续变化。</p>
      </div>
      <div class="confirm-compare-footer">
        <button class="ghost" on:click={() => { showFullCompareConfirm = false; }}>取消</button>
        <button class="primary" on:click={startFullCompare}>确认发起</button>
      </div>
    </div>
  </div>
{/if}

{#if showTimeCompareModal}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => { showTimeCompareModal = false; }}></button>
    <div class="modal time-compare-modal">
      <div class="modal-header">
        <div><h3>按时间段补数</h3>
        <p>按所选时间写入目标缺少的行。结束时间按你填写的时刻，不再自动改到当天结束。实时同步若在运行会先暂停，补数结束后自动恢复。</p></div>
        <button class="ghost icon" on:click={() => { showTimeCompareModal = false; }}><X size={17} /></button>
      </div>
      <div class="time-range-inputs">
        <label><span>开始时间</span><input type="datetime-local" step="1" bind:value={compareTimeFrom} /></label>
        <label><span>结束时间</span><input type="datetime-local" step="1" bind:value={compareTimeTo} /></label>
        <label class="repair-mismatch-option"><input type="checkbox" bind:checked={includeMismatches} /><span>同时覆盖字段不一致的行</span></label>
      </div>
      {#if timeCompareError}<div class="inline-error" style="margin:0 1.25rem 0.5rem">{timeCompareError}</div>{/if}
      <table class="data-table">
        <thead><tr><th style="width:2.5rem" aria-label="参与"></th><th>源表</th><th>目标表</th><th>时间字段</th></tr></thead>
        <tbody>
          {#each repairTablePageItems as item}
            <tr>
              <td style="text-align:center"><input type="checkbox" bind:checked={item.included} on:change={() => { if (item.included) loadCompareTableColumns(item); }} /></td>
              <td>{item.source_table}</td>
              <td>{item.target_table}</td>
              <td>
                {#if item.loadingColumns}
                  <span class="cell-sub">加载中...</span>
                {:else if !item.colsLoaded}
                  <span class="cell-sub">未加载</span>
                {:else if item.allColumns.length === 0}
                  <span class="cell-sub">无时间字段</span>
                {:else}
                  <select bind:value={item.cutoffColumn}>
                    {#each item.allColumns as col}<option value={col}>{col}</option>{/each}
                  </select>
                {/if}
              </td>
            </tr>
          {/each}
          {#if compareTables.length === 0}
            <tr class="empty-row"><td colspan="4"><div class="empty-state"><strong>暂无同步表</strong></div></td></tr>
          {/if}
        </tbody>
      </table>
      <div class="pager">
        <button class="ghost" disabled={compareTablePage <= 1} on:click={() => { compareTablePage -= 1; }}><ChevronLeft size={14} />上一页</button>
        <span>{compareTablePage} / {repairTableTotalPages}</span>
        <button class="ghost" disabled={compareTablePage >= repairTableTotalPages} on:click={() => { compareTablePage += 1; }}>下一页<ChevronRight size={14} /></button>
      </div>
      <div class="modal-actions">
        <button class="ghost" on:click={() => { showTimeCompareModal = false; }}>取消</button>
        <button class="primary" disabled={!compareTables.some(t => t.included && t.cutoffColumn)} on:click={startTimeCompare}>开始补数</button>
      </div>
    </div>
  </div>
{/if}

{#if showJobDetail}
  {@const cutoffs = showJobDetail.table_cutoffs ? Object.entries(showJobDetail.table_cutoffs) : []}
  {@const totalCutoffPages = Math.max(1, Math.ceil(cutoffs.length / jobDetailTablePageSize))}
  {@const cutoffPage = cutoffs.slice((jobDetailTablePage - 1) * jobDetailTablePageSize, jobDetailTablePage * jobDetailTablePageSize)}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => { showJobDetail = null; jobDetailTablePage = 1; }}></button>
    <div class="modal job-detail-modal">
      <div class="modal-header">
        <div><h3>{jobTypeText(showJobDetail.job_type, showJobDetail)} · 详情</h3></div>
        <button class="ghost icon" on:click={() => { showJobDetail = null; jobDetailTablePage = 1; }}><X size={17} /></button>
      </div>
      <div class="job-detail-time">
        <div><span>开始时间</span><strong>{showJobDetail.cutoff_from ? new Date(showJobDetail.cutoff_from).toLocaleString() : "不限"}</strong></div>
        <div><span>结束时间</span><strong>{showJobDetail.cutoff_time ? new Date(showJobDetail.cutoff_time).toLocaleString() : "不限"}</strong></div>
      </div>
      <div class="job-detail-section"><strong>参与表</strong><span class="job-detail-count">{cutoffs.length} 张表</span></div>
      {#if cutoffs.length > 0}
        <table class="data-table job-detail-table">
          <thead><tr><th>源表</th><th>目标表</th><th>筛选字段</th></tr></thead>
          <tbody>
            {#each cutoffPage as [tableId, col]}
              <tr><td>{taskTableMap[tableId]?.source || tableId}</td><td>{taskTableMap[tableId]?.target || tableId}</td><td>{col}</td></tr>
            {/each}
          </tbody>
        </table>
        {#if totalCutoffPages > 1}
          <div class="pager">
            <button class="ghost" disabled={jobDetailTablePage <= 1} on:click={() => { jobDetailTablePage -= 1; }}><ChevronLeft size={14} />上一页</button>
            <span>{jobDetailTablePage} / {totalCutoffPages}</span>
            <button class="ghost" disabled={jobDetailTablePage >= totalCutoffPages} on:click={() => { jobDetailTablePage += 1; }}>下一页<ChevronRight size={14} /></button>
          </div>
        {/if}
      {:else}
        <div class="empty-state">全部表</div>
      {/if}
      <div class="modal-actions"><button class="primary" on:click={() => { showJobDetail = null; jobDetailTablePage = 1; }}>关闭</button></div>
    </div>
  </div>
{/if}

{#if diffJob}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => (diffJob = null)}></button>
    <div class="modal diff-modal">
      <div class="modal-header">
        <div><h3>差异明细</h3><p>{jobTypeText(diffJob.job_type)} · {diffJob.started_at ? new Date(diffJob.started_at).toLocaleString() : "-"}</p></div>
        <button class="ghost icon" on:click={() => (diffJob = null)}><X size={17} /></button>
      </div>
      {#if diffError}<div class="inline-error modal-error">{diffError}</div>{/if}
      <table class="data-table diff-table">
        <thead><tr><th>主键</th><th>类型</th><th>状态</th><th>字段差异</th></tr></thead>
        <tbody>
          {#if repairDiffs.length === 0}<tr class="empty-row"><td colspan="4"><div class="empty-state"><strong>暂无差异明细</strong></div></td></tr>{/if}
          {#each repairDiffs as diff}
            <tr>
              <td><strong>{diff.source_pk}</strong><span class="cell-sub">{diff.source_table} → {diff.target_table}</span></td>
              <td>{diffTypeText(diff.diff_type)}</td>
              <td>{diff.status}</td>
              <td>
                {#if changedFields(diff).length > 0}
                  <div class="field-diff-list">
                    {#each changedFields(diff) as field}
                      <div class="field-diff-row">
                        <strong>{field.source_field} → {field.target_field}</strong>
                        <span>源：{valueText(field.source_value)}</span>
                        <span>目标：{valueText(field.target_value)}</span>
                      </div>
                    {/each}
                  </div>
                {:else}
                  <span class="cell-sub">按当前字段映射回查已一致，可能是旧对比结果或数据已被补齐。</span>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
      <div class="pager">
        <button class="ghost" disabled={diffPage <= 1} on:click={() => openDiffs(diffJob, diffPage - 1)}>上一页</button>
        <span>{diffPage} / {diffTotalPages}</span>
        <button class="ghost" disabled={diffPage >= diffTotalPages} on:click={() => openDiffs(diffJob, diffPage + 1)}>下一页</button>
      </div>
    </div>
  </div>
{/if}

{#if progressDetail}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => (progressDetail = null)}></button>
    <div class="modal confirm-modal progress-detail-modal">
      <div class="modal-header">
        <div><h3>同步说明</h3><p>{progressDetail.source} → {progressDetail.target}</p></div>
        <button class="ghost icon" on:click={() => (progressDetail = null)}><X size={17} /></button>
      </div>
      <div class="progress-detail-body">{progressDetail.message}</div>
      <div class="modal-actions"><button class="primary" on:click={() => (progressDetail = null)}>关闭</button></div>
    </div>
  </div>
{/if}

{#if statusDetail}
  <div class="modal-layer">
    <button class="modal-backdrop" aria-label="关闭" on:click={() => (statusDetail = null)}></button>
    <div class="modal confirm-modal progress-detail-modal">
      <div class="modal-header">
        <div><h3>运行状态详情</h3><p>{runtimeText(task.runtime_status)}</p></div>
        <button class="ghost icon" on:click={() => (statusDetail = null)}><X size={17} /></button>
      </div>
      <div class="progress-detail-body">{statusDetail}</div>
      <div class="modal-actions"><button class="primary" on:click={() => (statusDetail = null)}>关闭</button></div>
    </div>
  </div>
{/if}
