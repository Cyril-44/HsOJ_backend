# 题目读取性能

2026-10-27，在隔离 PostgreSQL 中构造 6,000 道题、18,000 份修订、120,000 条 ACL
及 10,000 条成员关系。新 API 通过本机回环 HTTP 读取，包含真实登录鉴权、序列化及
本页提交统计；验证码按测试配置关闭，MinIO 使用独立 HTTP fixture，不访问线上对象。
预热两次后每个接口连续测量 30 次。

| 读取 | HTTP P95 | 验收目标 |
| --- | --- | --- |
| 题型目录 | 0.34 ms | ≤20 ms |
| 指定题库第一页，返回 50 条 | 60.73 ms | ≤100 ms |
| 编辑快照 | 1.03 ms | ≤100 ms |

同一规模下直接调用查询服务，列表 P95 为 59.13 ms，编辑快照为 0.76 ms。
Chromium 的本地 API fixture 回归中，资源已加载后的 30 次 SPA 导航，编辑区可操作
时间 P95 为 73.2 ms；此值用于验证前端加载顺序，不等同于线上端到端耗时。
这些测量不包含外部验证码、跨机器网络或并发负载。

## 实现边界

题型目录直接读表。题目目录在 SQL 中匹配当前 ACL、成员与角色，选择草稿或发布
摘要，执行范围、筛选、计数、排序及分页。只在 LIMIT 后解码本页摘要。统计仅聚合
本页题目的当前评测修订，不读取源码、测试点、旧评测或文件工件。

编辑首屏只读当前快照，历史和测试点正文按需读取。题库、题型、语言目录并行请求，
目录失败或延迟不阻塞题面输入。权限事实仅在当前读取内复用，不保存业务缓存。

## 复现

所有连接变量必须指向隔离测试服务，不能指向项目正式数据库。

```bash
# 自动创建、应用当前 schema、验证并清理唯一的测试数据库。
CI_POSTGRES_URL="$TEST_POSTGRES_ADMIN_URL" bash ci/postgres.sh

# 要保留规模场景做 HTTP 测量，先准备应用当前 schema 的独立空库。
export UNIFIED_MODEL_TEST_DATABASE_URL="$TEST_DATABASE_URL"
UNIFIED_MODEL_BENCH=1 \
  go test ./internal/problem -run '^TestSQLWorkspaceDirectoryScale$' -count=1 -v
UNIFIED_MODEL_HTTP_BENCH=1 \
  go test ./ci/integration -run '^TestSQLProblemReadHTTPBudget$' -count=1 -v
```

第二组命令会向指定测试库添加规模 fixture。查询计划可通过
`UNIFIED_MODEL_QUERY_PLAN` 指定的私有文件保存。新库的索引已包含在 `db/schema.sql`；
`go run ./cmd/update-read-indexes` 供维护账户并发补索引，应用账户不需要 DDL 权限。

## 内容修订历史索引

当前帖子、讨论和回复读取无需这些索引即可工作；大修订历史会受益于按资源和修订号
倒序读取的索引。索引定义同时存在于 `db/schema.sql` 和
`internal/store/read_indexes.sql`。在已有数据库上，必须由 PostgreSQL 表所有者并发
安装；此操作不改写业务数据，也不重建表：

```bash
sudo -u postgres psql -X -v ON_ERROR_STOP=1 -d "$DATABASE_NAME" \
  < /home/cyril/HsOJ/api/internal/store/read_indexes.sql
```

应用角色没有创建这些索引的权限。部署完成后可运行
`go run ./cmd/update-read-indexes -check` 检查索引是否有效。
