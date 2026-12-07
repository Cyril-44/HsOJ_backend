# 管理员判题运行状态

这些接口仅供当前处于 active 状态的全站平台管理员使用。被授予查看某次提交权限的用户不会因此取得队列控制权或 worker 基础设施状态。接口只暴露必要的作业字段和 worker 遥测，不返回源码、测试数据、对象存储配置、环境变量或密钥。

## API

| 方法与路径 | 用途 | 主要参数/响应 |
| --- | --- | --- |
| `GET /admin/judge/workers` | 读取最近 45 秒心跳 | 返回 `items`、`asOf`；最多 200 条，包含 `lastSeenAt`。仅代表 Redis 中近期报告的 worker，不表示离线节点清单。 |
| `GET /admin/judge/queue` | 分页查看 queued/running 作业 | `page` 默认 1，`pageSize` 默认 50、最大 100；可用 `status=queued\|running` 筛选。响应包含 `items,total,page,pageSize,queued,running`；计数来自已持久化的 revision 状态，不包括独立 IDE 运行。`publishedAt` 表示任务已派发。 |
| `POST /admin/judge/queue/{jobId}/terminate` | 终止队列中或运行中的作业 | UUID 路径、`Idempotency-Key` 和 JSON `{ "reason": "..." }`。成功返回已持久化为 `failed/system_error` 的结果。 |

队列作业只包含 `jobId,submissionId,revisionId,status,problemSlug,problemTitle,language,createdAt,publishedAt,contestId,batchId,progress` 等运行状态字段。`publishedAt`、竞赛/批次标识和进度可为空。worker 项目包括 `id,hostname,consumer,cpus,concurrency,logicalCpuCount,cpuModel,hostMemoryBytes,jobMemoryLimitBytes,workerMemoryLimitBytes,sandbox,startedAt,lastSeenAt`。`cpus` 是实际分配的 CPU 编号数组；并发数不超过数组长度。`hostMemoryBytes` 是主机物理内存，`jobMemoryLimitBytes` 是单作业限制，`workerMemoryLimitBytes` 是 worker 服务有效的 cgroup v2 内存上限（仅在有限时出现）。

## 刷新与终止

前台页面约每 5 秒刷新一次，并确保同一资源请求不重叠；页面进入后台时暂停轮询。`503 judge_telemetry_unavailable` 表示 Redis 遥测不可用，不能解释为所有 worker 离线。队列接口的 `503` 表示数据库/判题状态不可用。终止返回 `409 judge_job_not_active` 时，作业已不再处于可终止状态；`404` 表示作业不存在；`503` 表示终止写入或 Redis 通知无法完成。终止流程在同一业务写事务中锁定 outbox、向 Redis 写入终止标记（最多等待 2 秒），然后更新 outbox、revision 和 batch 并提交。若 Redis 标记已写入但 PostgreSQL 随后提交失败，已升级的 worker 上报终态后可参与对已投递任务的协调恢复。成功响应表示数据库事务已提交，不保证子进程已即时退出；worker 在执行前及运行期间约每 2 秒检查标记，因此实际中断可能有短暂延迟。

终止会将该 job 标记为 `failed`，verdict 为 `system_error`，消息为 `terminated by admin`，并记录操作理由。它不会删除提交或历史记录。对于调用超时，可使用相同 `Idempotency-Key` 重试，并通过队列接口确认状态。

## 部署与回滚边界

Redis 需允许 API 对 `oj:judge:workers` 执行有界 sorted-set 读取，并允许 API 对 `oj:judge:terminated` 执行 `SADD`。Worker 需对心跳键执行 `ZADD`/过期维护，并对终止集合执行 `SISMEMBER`；具体 ACL 应仅授予这些键前缀及所需命令，禁止通配访问其他业务键。终止集合没有 TTL，需按部署容量规划保留策略；不得由 API 清理仍可能被 worker 查询的标记。

部署顺序：先配置并验证 Redis ACL，再升级 worker 并确认心跳持续出现，确认所有 worker 均已升级并持续报告心跳后，再启用/部署 API 路由；滚动升级期间不要启用终止功能。回滚 API 可关闭管理入口；回滚 worker 前应停止新的终止操作并确认运行任务状态。不要清空共享 Redis 键或重建业务数据库。此文档描述接口约定；生产变更由平台发布流程执行。数据库索引迁移为 `db/migrations/admin-judge-queue.sql`，部署前按 API 数据库迁移流程应用。
