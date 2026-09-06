# HsOJ Backend

第一版采用模块化单体 API 加独立 Judge Worker。当前应用层已提供健康检查、注册/登录、访问令牌、中英文 i18n、鉴权用户、题目/提交占位接口和 WebSocket 事件通道；持久化数据库模型见 [`db/schema.sql`](./db/schema.sql)。完整 API 边界、reCAPTCHA 策略、权限与版本/撤回语义见 [`docs/structure.md`](./docs/structure.md)。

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

### 配置文件与优先级

可将 [`config.example.yaml`](./config.example.yaml) 复制为本地的
`config.yaml`；启动时会自动读取它。也可用 `CONFIG_FILE=/path/config.yaml`
指定路径。优先级为 **内置默认值 < YAML < 环境变量**，因此 Docker、systemd、
Kubernetes Secret 注入的环境变量始终覆盖文件配置。

`config.yaml` 已被 Git 忽略。不要将 `DATABASE_URL`、MinIO access/secret
key、JWT secret 或 reCAPTCHA secret 写入其中；生产环境应通过 Secret 管理系统
设置相应环境变量。详细配置表与 reCAPTCHA 策略见
[`docs/configuration.md`](./docs/configuration.md)。

### 服务端口

| 变量 | 默认值 | 说明 |
|---|---:|---|
| `HTTP_PORT` | `8080` | API 对外暴露端口 |
| `HTTP_ADDR` | `:8080` | API 完整监听地址；设置后优先于 `HTTP_PORT` |
| `JUDGE_PORT` | `9090` | Judge Worker 健康/运维端口，不是业务 API |
| `JUDGE_ADDR` | `:9090` | Worker 完整监听地址；设置后优先于 `JUDGE_PORT` |

### 数据库、缓存和对象存储

`DATABASE_URL`、`REDIS_URL`、`MINIO_ENDPOINT`、`MINIO_ACCESS_KEY`、
`MINIO_SECRET_KEY`、`MINIO_USE_SSL`。

### 鉴权和通信

`JWT_ACCESS_SECRET`、`JWT_REFRESH_SECRET`、`ACCESS_TOKEN_TTL`、
`REFRESH_TOKEN_TTL`、`WEBSOCKET_ALLOWED_ORIGINS`、`JUDGE_JOBS_STREAM`、
`JUDGE_RESULTS_STREAM`、`JUDGE_GROUP`、`JUDGE_CONSUMER` 和
`JUDGE_RECLAIM_AFTER`。

## 启动

```bash
HTTP_PORT=8080 go run ./cmd/api
JUDGE_PORT=9090 go run ./cmd/judge-worker
```

API 通过 `oj:judge:jobs` 投递版本化 `judge.job`，消息中的对象只携带短期
MinIO URL、UUID、sha256 和大小；Worker 从 `judge-workers` 消费，结果写入
`oj:judge:results`，成功发布结果后才 ACK。Worker 不连接 PostgreSQL，不接受用户
shell 命令，执行边界统一通过 isolate。前端使用 Bearer Token 和 `/api/v1/ws`
接收事件，并在断线后用提交 REST 接口恢复状态。详细协议见
[`docs/judge-worker-communication.md`](./docs/judge-worker-communication.md)。

## 本地运行教程

启动 Redis 后创建 Consumer Group：

```bash
redis-cli XGROUP CREATE oj:judge:jobs judge-workers '$' MKSTREAM
redis-cli XGROUP CREATE oj:judge:results backend-results '$' MKSTREAM
```

终端一启动 API 和 Worker：

```bash
HTTP_PORT=8080 HTTP_ADDR=0.0.0.0:8080 go run ./cmd/api
JUDGE_PORT=9090 JUDGE_ADDR=0.0.0.0:9090 go run ./cmd/judge-worker
```

检查两个端口：

```bash
curl http://127.0.0.1:8080/healthz
curl http://127.0.0.1:9090/healthz
```

API 文档位于 [`api/openapi.yaml`](./api/openapi.yaml)。前端连接
`http://<api-host>:<HTTP_PORT>/api/v1`，WebSocket 连接
`ws://<api-host>:<HTTP_PORT>/api/v1/ws`；`JUDGE_PORT` 只供部署探活和运维，
不要暴露到公网。生产环境应将 API 和 Worker 放在同一私有网络，Worker 只访问
Redis、MinIO 和 isolate。
