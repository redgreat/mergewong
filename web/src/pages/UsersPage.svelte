<script>
  import { RefreshCw, UsersRound } from "@lucide/svelte";

  export let users = [];
  export let userPage = 1;
  export let userPageSize = 10;
  export let userTotal = 0;
  export let currentUserId = 0;
  export let onPrev = () => {};
  export let onNext = () => {};
  export let onOpenNew = () => {};
  export let onEdit = () => {};
  export let onDelete = () => {};
  export let onRefresh = () => {};
  export let onNotify = () => {};
  export let onRotateMcp = async () => null;

  let mcpConfirmUser = null;

  function mcpEndpoint() {
    const apiBase = import.meta.env.VITE_API_BASE;
    if (apiBase) return new URL("/mcp", apiBase).toString();
    return `${window.location.origin}/mcp`;
  }

  async function confirmRotateMcp() {
    const user = mcpConfirmUser;
    mcpConfirmUser = null;
    if (!user) return;
    let rotated;
    try {
      rotated = await onRotateMcp(user);
    } catch (err) {
      onNotify(err.message || "重置 MCP 密钥失败", "error");
      return;
    }
    if (!rotated?.mcp_key) {
      onNotify("重置 MCP 密钥失败，请刷新后再试", "error");
      return;
    }
    const config = {
      mcpServers: {
        mergewong: {
          url: mcpEndpoint(),
          headers: { "X-Access-Key": rotated.mcp_key }
        }
      }
    };
    const text = JSON.stringify(config, null, 2);
    try {
      if (navigator.clipboard && window.isSecureContext) {
        await navigator.clipboard.writeText(text);
      } else {
        const area = document.createElement("textarea");
        area.value = text;
        area.setAttribute("readonly", "");
        area.style.position = "fixed";
        area.style.left = "-9999px";
        document.body.appendChild(area);
        area.select();
        const ok = document.execCommand("copy");
        area.remove();
        if (!ok) throw new Error("copy failed");
      }
      onNotify(user.status === 1 ? `已复制 ${user.username} 的 MCP 配置` : `已复制 ${user.username} 的 MCP 配置。该用户当前已禁用，启用后才能连接`, "info");
    } catch (_) {
      onNotify("密钥已重置但复制失败，请检查浏览器剪贴板权限后再次点击重置/复制", "error");
    }
  }
</script>

<section class="workspace-panel">
  <div class="card-header">
    <div></div>
    <div class="header-actions">
      <span class="record-count">共 {userTotal} 个用户</span>
      <button class="ghost icon-text" on:click={onRefresh}><RefreshCw size={15} />刷新</button>
      <button on:click={onOpenNew}>新增用户</button>
    </div>
  </div>
  <div class="table-scroll"><table class="data-table">
    <thead><tr><th>用户名</th><th>邮箱</th><th>角色</th><th>状态</th><th>创建时间</th><th>操作</th></tr></thead>
    <tbody>
      {#each users as user}
        <tr>
          <td><strong>{user.username}</strong>{#if user.id === currentUserId}<span class="self-label">当前用户</span>{/if}</td>
          <td>{user.email || "-"}</td>
          <td><span class="pill">{user.role === "admin" ? "管理员" : "只读用户"}</span></td>
          <td><span class={`pill ${user.status === 1 ? "success" : "muted"}`}>{user.status === 1 ? "启用" : "禁用"}</span></td>
          <td>{new Date(user.created_at).toLocaleString()}</td>
          <td class="row-actions">
            <button class="ghost" on:click={() => onEdit(user)}>编辑</button>
            <button class="ghost" title="重置该用户的 MCP 密钥并复制接入配置" on:click={() => (mcpConfirmUser = user)}>重置/复制 MCP</button>
            <button class="danger" disabled={user.id === currentUserId} on:click={() => onDelete(user)}>删除</button>
          </td>
        </tr>
      {/each}
      {#if users.length === 0}
        <tr class="empty-row"><td colspan="6"><div class="empty-state"><span class="empty-icon"><UsersRound size={24} /></span><strong>暂无用户</strong><button on:click={onOpenNew}>新增用户</button></div></td></tr>
      {/if}
    </tbody>
  </table></div>
  <div class="pager">
    <button class="ghost" disabled={userPage <= 1} on:click={onPrev}>上一页</button>
    <span>{userPage} / {Math.max(1, Math.ceil(userTotal / userPageSize))}</span>
    <button class="ghost" disabled={userPage >= Math.ceil(userTotal / userPageSize)} on:click={onNext}>下一页</button>
  </div>
</section>

<svelte:window on:keydown={(event) => event.key === "Escape" && mcpConfirmUser && (mcpConfirmUser = null)} />
{#if mcpConfirmUser}
  <div class="modal-layer">
    <button class="modal-backdrop" type="button" aria-label="关闭" on:click={() => (mcpConfirmUser = null)}></button>
    <div class="modal confirm-modal confirm-compare-modal" role="dialog" aria-modal="true">
      <div class="confirm-compare-body">
        <h3>重置 MCP 密钥</h3>
        <p>将为 <strong>{mcpConfirmUser.username}</strong> 重置 MCP 密钥，并自动复制新的接入配置到剪贴板。</p>
        <p class="confirm-compare-warn">重置后旧密钥立即失效，使用旧密钥的客户端需要更新配置。请确认服务端已启用 mcp.enabled。</p>
      </div>
      <div class="confirm-compare-footer">
        <button class="ghost" on:click={() => (mcpConfirmUser = null)}>取消</button>
        <button class="primary" on:click={confirmRotateMcp}>重置并复制配置</button>
      </div>
    </div>
  </div>
{/if}
