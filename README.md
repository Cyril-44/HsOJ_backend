# HsOJ Backend

OnlineJudge 后端，采用 Go 模块化单体 API 与独立 Judge Worker。PostgreSQL
保存业务状态，MinIO 保存文件，Redis Streams 传递评测任务与结果。
支持用户与权限、题库与版本管理、提交评测、团队、比赛、博客和讨论区。
首个注册用户自动成为网站管理员。

## 本地启动

1. 准备 PostgreSQL、Redis 和 MinIO，初始化数据库：

   ```bash
   createdb hsoj
   psql hsoj -f db/schema.sql
   ```

2. 将 [`config.example.yaml`](./config.example.yaml) 复制为 `config.yaml`，
   按其中注释设置服务连接，使用环境变量注入密钥。
   配置加载规则见 [`docs/configuration.md`](./docs/configuration.md)。

3. 安装依赖并启动 API：

   ```bash
   go mod download
   go run ./cmd/api
   ```

4. 检查服务（默认端口）：

   ```bash
   curl http://127.0.0.1:8080/healthz
   ```

评测由独立 Worker 执行。API 和 Worker 按 `message_type` 解析 `payload`，
共同遵循[评测消息契约](./api/judge-protocol.schema.json)。任务携带文件表和题型配置，
Worker 使用自己的 MinIO 凭据拉取文件。

## 开发

```bash
go test ./...
go vet ./...
go build -o bin/api ./cmd/api
```

清 SQL + RedisStream 重建：

```bash
bash ./db/rebuild.sh
```

数据库结构变更后，重建数据库不会更新已编译的 API。使用 `bin/api`
启动时需重新构建；使用本地系统服务时，构建后重启服务：

```bash
go build -o bin/api ./cmd/api
systemctl --user restart hsoj-api.service
```

API 使用 `hsoj_api` 专用账户；管理员建表后执行 `db/api-permissions.sql`
授权，具体权限及重建说明见 [`db/README.md`](./db/README.md)。

## 文档

- [架构与接口约定](./docs/structure.md)
- [开发约束](./docs/development-constraints.md)
- [通用文件上传与导入限制](./docs/upload-limits.md)
- [判题上传限制](./docs/judge-upload-limits.md)
- [域与权限模型](./docs/domain-authorization.md)
- [OpenAPI](./api/openapi.yaml)
- [前端文件模块更新提示词](./docs/frontend-file-storage-prompt.md)
- [前端题面编辑更新提示词](./docs/frontend-problem-statement-prompt.md)
- [前端评测配置与提交更新提示词](./docs/frontend-judge-prompt.md)
- [数据库结构](./db/schema.sql)
- [评测消息协议](./api/judge-protocol.schema.json)
- [评测机实现提示词](./docs/judge-backend-prompt.md)
- [错误码目录（前端本地化用）](./docs/error-codes.md)
- [前端语言列表与在线 IDE 更新提示词](./docs/frontend-ide-languages-prompt.md)
- [前端高级搜索与翻译更新提示词](./docs/frontend-translation-search-prompt.md)
