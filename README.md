# HsOJ Backend

第一版采用模块化单体 API 加独立 Judge Worker。数据持久化：PostgreSQL
（`DATABASE_URL`，服务状态 JSONB checkpoint + 文件登记表）+ MinIO 对象存储
（`MINIO_*`，bucket `hsoj-files`；数据库只存文件 uuid，便于整体回滚）；无
DB/MinIO 时自动降级为内存模式。首个注册用户自动成为网站管理员。当前应用层已提供健康检查、注册/登录、访问令牌、中英文 i18n、用户资料/安全设置、主(本地)题库、题目版本与测试点版本、权限授予、提交记录、实时 SSE 评测结果和 WebSocket 事件通道；统一团队域（UUID 加入、黑名单、角色等级）、按位权限覆盖（域内/全局 allow/deny）、比赛引擎（fully_open/CSP/NOI/ACM 封榜榜单、赛时私有题目临时提权）、贴吧式讨论区与 Markdown 博客（共享评论/跟帖组件、楼层搜索排序、隐藏下架审核、全域/团队/个人三级可见性）也已落地；持久化数据库模型见 [`db/schema.sql`](./db/schema.sql)。完整 API 边界、reCAPTCHA 策略、权限与版本/撤回语义见 [`docs/structure.md`](./docs/structure.md)，域与权限模型见 [`docs/domain-authorization.md`](./docs/domain-authorization.md)。

## 初始化

```bash
createdb hsoj
psql "$DATABASE_URL" -f db/schema.sql
psql "$DATABASE_URL" -f db/seed.sql
go mod download
go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.27.0
sqlc generate
go test ./...
go build -o bin/api ./cmd/api
go build -o bin/judge-worker ./cmd/judge-worker
```

## 环境变量

### 配置文件与优先级

可将 [`config.example.yaml`](./config.example.yaml)（**含全部配置项及中文注释**）
复制为本地的 `config.yaml`；启动时会自动读取它。也可用
`CONFIG_FILE=/path/config.yaml` 指定路径。优先级为 **内置默认值 < YAML <
环境变量**，因此 Docker、systemd、Kubernetes Secret 注入的环境变量始终
覆盖文件配置。密钥类字段（数据库密码、MinIO/JWT/reCAPTCHA secret）在示例
中留空，建议仅经环境变量注入。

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
| `JUDGE_STUB_CONSUMER` | `false` | 是否让内置桩 worker 消费任务流。同一消费组内两个 worker 会互相抢单，因此默认关闭；仅在没有外部评测机的离线开发环境显式设为 `true` |

### 数据库、缓存和对象存储

`DATABASE_URL`、`REDIS_URL`、`MINIO_ENDPOINT`、`MINIO_ACCESS_KEY`、
`MINIO_SECRET_KEY`、`MINIO_USE_SSL`、`MINIO_BUCKET`（默认 `hsoj-files`）。

### 鉴权和通信

`JWT_ACCESS_SECRET`、`JWT_REFRESH_SECRET`、`ACCESS_TOKEN_TTL`、
`REFRESH_TOKEN_TTL`、`WEBSOCKET_ALLOWED_ORIGINS`、`JUDGE_JOBS_STREAM`、
`JUDGE_RESULTS_STREAM`、`JUDGE_GROUP`、`JUDGE_CONSUMER` 和
`JUDGE_RECLAIM_AFTER`。

## 启动

```bash
HTTP_PORT=8080 go run ./cmd/api
# JUDGE_PORT=9090 go run ./cmd/judge-worker
```

API 通过 `oj:judge:jobs` 投递版本化 `judge.job`（协议 v2：XADD 字段
`schema_version`/`message_type`，payload 即 Job 对象本身，权威 schema 见
[`api/judge-protocol.schema.json`](./api/judge-protocol.schema.json)；畸形消息由
worker 写入 `oj:judge:dead`）。当前早期传输 adapter 使用
`/tmp/problem/<submissionId>/<revisionNo>/` 下的只读临时目录，对象携带相对路径、
UUID、sha256 和大小；Worker 从 `judge-workers` 消费，结果写入
`oj:judge:results`，成功发布结果后才 ACK。Worker 不连接 PostgreSQL，不接受用户
shell 命令，执行边界统一通过 isolate。前端使用 Bearer Token 订阅
`/submissions/{id}/events` 获取实时结果，也可用提交 REST 接口恢复状态。
Worker 实现交接提示词见 [`docs/judge-backend-prompt.md`](./docs/judge-backend-prompt.md)。

## 本地运行教程

启动 Redis 后创建 Consumer Group：

```bash
redis-cli XGROUP CREATE oj:judge:jobs judge-workers '$' MKSTREAM
redis-cli XGROUP CREATE oj:judge:results backend-results '$' MKSTREAM
```

终端一启动 API 和 Worker：

```bash
HTTP_PORT=8080 HTTP_ADDR=0.0.0.0:8080 go run ./cmd/api
# 已部署外部评测机（共享 judge-workers 消费组）时保持默认（桩消费者关闭，
# worker 仅提供 healthz）；纯离线开发才打开桩消费者：
JUDGE_PORT=9090 JUDGE_ADDR=0.0.0.0:9090 JUDGE_STUB_CONSUMER=true go run ./cmd/judge-worker
```

检查两个端口：

```bash
curl http://127.0.0.1:8080/healthz
curl http://127.0.0.1:9090/healthz
```

API 文档位于 [`api/openapi.yaml`](./api/openapi.yaml)。前端连接
`http://<api-host>:<HTTP_PORT>`，WebSocket 连接
`ws://<api-host>:<HTTP_PORT>/ws`；`JUDGE_PORT` 只供部署探活和运维，
不要暴露到公网。生产环境应将 API 和 Worker 放在同一私有网络，Worker 只访问
Redis、MinIO 和 isolate。
