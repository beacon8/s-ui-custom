# 100k｜03D 恢复/导入切库与订阅请求互斥

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-fence`
- 分支：`beacon8/sui100k-fence`
- 起点：`2144d27700f632eb154416bdbcc1b64d2803d6ce`
- 范围：`api/restore_fence.go`、新增 `service/restore_fence.go`、`sub/subHandler.go` 仅订阅组路由准入、`restore_fence*` 专用测试、本文件。未改 cronjob、app、核心、计费、schema、旧测试、cron 或路由业务处理。

## 实现

- 单一进程内读写准入 `service.DatabaseSwitchFence`（`TryEnterNormal/EndNormal`、`TryEnterSwitch/EndSwitch`、`Block`、`ResetForTest`）位于 `service/restore_fence.go`。API 与订阅都复用这一个互斥量，没有第二套独立锁。
- API 调用点：`api/restore_fence.go:databaseSwitchFenceMiddleware` 在 `/api`、`/apiv2` 路由组进入：`restoreConfirm`/`importdb` 取独占，其余请求取共享；失败/panic 通过 defer 释放，结果不确定/提交后失败沿用 `Block` 隔离并由既有逻辑刷新鉴权、清理预览。
- 订阅调用点：`sub/subHandler.go:initRouter` 在订阅路由组（个人、组、成员、legacy、HEAD、view/成员详情）统一挂 `subscriptionFenceMiddleware`。请求在进入任何 handler（查库或渲染缓存）前取共享槽，结束时 defer 释放；panic 时同样归还计数。
- 后续 cron 可复用最小形式：进入前调用 `ok, reason := service.DatabaseSwitchFence.TryEnterNormal()`，成功则 `defer service.DatabaseSwitchFence.EndNormal()`；切库任务使用 `TryEnterSwitch/EndSwitch`（非阻塞，busy 不排队）。本轮未改 cron，不接管任何后台任务。
- 切库中、结果不确定或已隔离时，订阅路由在 handler 前返回固定 `503 Service Unavailable`、`Cache-Control: no-store`、`Pragma: no-cache`、无 `Subscription-Userinfo`、非空纯文本；不返回内部隔离消息或库内数据，也不被客户端视为 200 空订阅成功。
- API 原有业务/鉴权/JSON 失败语义与测试夹具保留；普通并发请求共享准入，在途订阅请求期间切库立即非阻塞 busy，不消费待确认预览。正常成功后准入解除，订阅首次请求仍先对当前库重新鉴权再查渲染缓存，跨库旧凭据不会因热缓存命中而返回旧数据（未新增或修改缓存实现）。

## 定向验证

环境：macOS arm64，Go 1.27.3，`GOPROXY=off`；SQLite 使用每用例临时目录；PostgreSQL 17.10 为本次私有临时集群（`/tmp/sui-fence-pg-*`，仅私有 Unix socket，`-h ''` 禁 TCP），随机回环 httptest，仅合成数据。

- 新增定向 `-race -count=1 -v`：
  - `go test -race ./api -run 'TestRestoreFence|TestRestoreInvalidates|TestRestoreUncertain|TestRestoreDefinite|TestRestoreRestart|TestImportDB|TestV6BRestore|TestV6BImportDB|TestDatabaseSwitchFence|TestImportDBSwitchFencesSubscription'`：SQLite + PG 均通过（本机私有日志 `/tmp/sui-fence-existing-api-race.log`）；新增订阅互斥 5 项复跑见 `/tmp/sui-fence-new-api-race-final.log`。
  - `go test -race ./sub -run 'TestSubscription02A|TestSubscription02C|TestLegacyNamePath|TestLegacySubscriptionRoutes|TestCustomer(GroupView|MemberData|ClientView|Subscriptions)|TestGroupAndPersonalSubscriptionLinks|TestSubscriptionFence|TestSubscriptionAccessLog|TestSubscriptionExpiry'`：SQLite + PG 通过（`/tmp/sui-fence-sub-race.log`）。
  - `go test -race ./service ./sub -run 'TestDatabaseSwitchFence|TestSubscriptionFence'`：通过。
- 覆盖：切库独占期间所有订阅路由 503/no-store/统一响应且 DB 查询为 0；在途订阅查询阻塞切库 busy 且预览文件与 pending 保留；不确定结果隔离期间订阅拒绝；原始 importdb 切库与预写失败释放、成功后的旧凭据热缓存拒绝与新库首次鉴权；普通并发、panic/defer 计数与 API/订阅共享同一准入。

## 未覆盖与回退

- 未覆盖：CLI 跨进程停服、cron 后台停写/结清、核心与出口停写、跨进程维护锁、前端/浏览器、真实外部网络、容量压测；未跑全仓整包、Linux 安装或前端构建。
- 回退：撤销本分支本地提交即可，回到起点 `2144d27700f632eb154416bdbcc1b64d2803d6ce`；无数据库 schema/数据迁移改动。
