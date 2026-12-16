<script>
  import { BellRing, Database, MonitorCog, PanelLeftClose, PanelLeftOpen, ScrollText, UserRoundCog, Workflow } from "@lucide/svelte";

  export let token = "";
  export let view = "login";
  export let setView = (v) => {};
  export let sidebarCollapsed = false;
  export let toggleSidebar = () => {};
  export let role = "viewer";

  function navigate(v) {
    setView(v);
    sidebarCollapsed = true;
  }
</script>

<aside class="sidebar" class:collapsed={sidebarCollapsed}>
  <div class="brand-block">
    <div class="brand-row">
      <div class="brand"><span class="brand-mark"><img src="/favicon.png" alt="logo" width="24" height="24" style="border-radius:6px;display:block;" /></span><span class="brand-name">数据同步</span></div>
      <button class="icon-button sidebar-toggle" aria-label={sidebarCollapsed ? "展开侧栏" : "收起侧栏"} title={sidebarCollapsed ? "展开侧栏" : "收起侧栏"} on:click={toggleSidebar}>
        {#if sidebarCollapsed}<PanelLeftOpen size={18} />{:else}<PanelLeftClose size={18} />{/if}
      </button>
    </div>
  </div>
  {#if token}
    <nav class="menu">
      <button aria-label="数据库连接" title="数据库连接" class:active={view === "connections"} on:click={() => navigate("connections")}>
        <span class="menu-icon"><Database size={18} /></span>
        <span class="menu-text">数据库连接</span>
      </button>
      <button aria-label="同步任务" title="同步任务" class:active={view === "tasks"} on:click={() => navigate("tasks")}>
        <span class="menu-icon"><Workflow size={18} /></span>
        <span class="menu-text">同步任务</span>
      </button>
      <button aria-label="同步日志" title="同步日志" class:active={view === "logs"} on:click={() => navigate("logs")}>
        <span class="menu-icon"><ScrollText size={18} /></span>
        <span class="menu-text">同步日志</span>
      </button>
      <button aria-label="预警管理" title="预警管理" class:active={view === "alerts"} on:click={() => navigate("alerts")}>
        <span class="menu-icon"><BellRing size={18} /></span>
        <span class="menu-text">预警管理</span>
      </button>
      <button aria-label="服务器监控" title="服务器监控" class:active={view === "server_monitor"} on:click={() => navigate("server_monitor")}>
        <span class="menu-icon"><MonitorCog size={18} /></span>
        <span class="menu-text">服务器监控</span>
      </button>
      {#if role === "admin"}
        <button aria-label="用户管理" title="用户管理" class:active={view === "users"} on:click={() => navigate("users")}>
          <span class="menu-icon"><UserRoundCog size={18} /></span>
          <span class="menu-text">用户管理</span>
        </button>
      {/if}
    </nav>
    <div class="sidebar-footer">
      <span class="sidebar-copyright">© {new Date().getFullYear()} wangcw</span>
    </div>
  {/if}
</aside>
