# HsOJ Backend

第一版采用模块化单体 API 加独立 Judge Worker。当前应用层已提供健康检查、注册/登录、访问令牌、中英文 i18n、鉴权用户、题目/提交占位接口和 WebSocket 事件通道；持久化数据库模型见 [`db/schema.sql`](./db/schema.sql)，设计说明见 [`docs/database-framework.md`](./docs/database-framework.md)。

## 初始化

```bash
createdb hsoj
psql "$DATABASE_URL" -f db/schema.sql
psql "$DATABASE_URL" -f db/seed.sql
# 生产环境可使用 db/migrations/0001_initial.sql 代替 schema.sql
go mod download
go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.27.0
sqlc generate
go test ./...
go build ./cmd/api
go build ./cmd/judge-worker
```

## 环境变量

除基础配置外，通信配置包括 `JUDGE_JOBS_STREAM`、`JUDGE_RESULTS_STREAM`、
`JUDGE_GROUP`、`JUDGE_CONSUMER` 和 `JUDGE_RECLAIM_AFTER`。

## 启动

```bash
go run ./cmd/api
go run ./cmd/judge-worker
```

API 通过 `oj:judge:jobs` 投递版本化 `judge.job`，消息中的对象只携带短期
MinIO URL、UUID、sha256 和大小；Worker 从 `judge-workers` 消费，结果写入
`oj:judge:results`，成功发布结果后才 ACK。Worker 不连接 PostgreSQL，不接受用户
shell 命令，执行边界统一通过 isolate。前端使用 Bearer Token 和 `/api/v1/ws`
接收事件，并在断线后用提交 REST 接口恢复状态。详细协议见
[`docs/judge-worker-communication.md`](./docs/judge-worker-communication.md)。
