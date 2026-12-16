# AI / 开发协作指南

## 项目目标

MergeWong 是 Go + Svelte 的中小型数据库同步服务。实现优先级依次是：正确性、可恢复性、可观测性、性能、连接器数量。不要把“定时轮询增量”描述成 CDC 实时同步。

## 修改前先读

- `README.md`：产品范围和当前能力；
- `doc/ARCHITECTURE.md`：现状、风险和目标架构；
- `doc/ROADMAP.md`：迭代顺序。

## 代码边界

- `internal/services/sync_service.go` 是当前原型同步核心，重构时保持 handler API 可迁移。
- 元数据 CRUD 可以使用 GORM；数据同步链路优先使用 `database/sql` 和显式方言适配。
- 所有同步进度必须写入独立检查点，不能依赖目标表 `MAX()`。
- 目标写入按 at-least-once 设计，必须通过主键 upsert 保证幂等。
- 表名和列名不能作为值参数绑定，必须经过白名单校验和方言引用。
- 新增数据库类型时，Reader、Writer 和元数据库支持要分别声明，不要笼统声称“已支持”。
- 不要提交真实数据库密码、JWT secret、生成日志、构建产物或本地配置。

## 同步语义检查清单

涉及同步代码的变更必须回答：

1. 检查点在何时推进？
2. 批次成功但检查点写入前崩溃会怎样？
3. 相同增量值的多行如何稳定分页？
4. 重跑是否幂等？
5. 更新和删除如何表达？
6. 同一任务能否重叠执行？
7. 大表是否存在全表载入或长事务？

## 验证

```bash
go test ./...
cd web && npm ci && npm run build
```

同步语义变更还应增加数据库集成测试，至少覆盖：初始全量、增量新增、已有行更新、软/物理删除策略、同游标值多行、批次中断恢复和重复执行。

## 已知遗留

项目从 `apiwong` 复制而来，Go module、import、二进制名、Docker 名称、页面标题及部分文档仍有旧名称。统一重命名应作为一个独立变更完成，并在改后运行全量编译和容器构建验证。

## CDC 过滤语义（custom_where）

- 带 `custom_where` 的表，CDC 不信任事件值，按主键回源查询 `WHERE pk IN (...) AND (custom_where)`：命中 upsert、未命中按目标主键删除。这同时覆盖插入、移入、移出、源端删除四种情况，且重放幂等。
- 无过滤条件的表保持事件直写路径，零额外开销；不要在公共路径上为所有表加回源查询。
- 同一事务（含合并缓冲）内同一主键只保留最后一个操作，避免 delete-then-insert（REPLACE INTO）被重放成先写后删。
- `applyCDCTransaction` 的 task 参数不能为 nil（过滤表需要 SourceDB 回源）；在线加表追平路径也走同一函数。

## MySQL 集成测试

`internal/services/cdc_filter_integration_test.go` 由 `MW_TEST_MYSQL_DSN` 环境变量启用，未设置时自动跳过。测试会在目标实例上 DROP/CREATE `mw_itest_src`、`mw_itest_dst` 两个库，**不要指向有业务数据的实例**。本机已解压便携 MariaDB 到 `D:\mwtest`（root/root，端口 3307）：

```bash
cd /d/mwtest/mariadb-11.4.14-winx64 && bin/mysqld.exe --datadir='D:\mwtest\data' --port=3307 --log-bin=mysql-bin --binlog-format=ROW --server-id=1 --expire-logs-days=7 --console &
MW_TEST_MYSQL_DSN='root:root@tcp(127.0.0.1:3307)/?charset=utf8mb4&parseTime=True&loc=Local' go test ./internal/services/ -run TestCDCFilterIntegration -v
```

启动参数必须带 `--log-bin`（CDC 链路测试需要 binlog）；重置链路用例（task_reset_integration_test.go）还会 DROP/CREATE `mw_itest_sys` 系统库。CI（test.yml / release.yml）用 mysql:8.4 service 自动跑同一批测试。

## 前端工具链

vite 8 + svelte 5 + @lucide/svelte（lucide-svelte 已弃用改名）。npm audit 必须保持 0 vulnerabilities；升级依赖后跑 `npm audit` 确认。svelte 5 兼容模式下 `on:` 指令和 `$:` 响应式语句仍可用，但新代码应使用 runes 风格。
