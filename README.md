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

`APP_ENV`、`HTTP_ADDR`、`DATABASE_URL`、`REDIS_URL`、`MINIO_ENDPOINT`、`MINIO_ACCESS_KEY`、`MINIO_SECRET_KEY`、`MINIO_USE_SSL`、`JWT_ACCESS_SECRET`、`JWT_REFRESH_SECRET`、`ACCESS_TOKEN_TTL`、`REFRESH_TOKEN_TTL`、`WEBSOCKET_ALLOWED_ORIGINS`。

## 启动

```bash
go run ./cmd/api
go run ./cmd/judge-worker
```

生产部署时 API 通过 Redis Stream `judge.jobs` 投递任务，Worker 使用私有 MinIO bucket 下载源文件/测试数据，使用 `isolate` 编译和运行用户代码，再通过事件总线更新提交状态。前端使用 `Authorization: Bearer <accessToken>`，通过 `/api/v1/ws` 接收事件，并在断线后用提交 REST 接口恢复状态。
