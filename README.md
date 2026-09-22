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
   psql hsoj -f db/seed.sql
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

实际评测需接入独立评测机（协议 v3：任务携带对象存储文件表 + 题型配置，
评测机自带 MinIO 凭据拉取文件），协议与接入说明见
[`api/judge-protocol.schema.json`](./api/judge-protocol.schema.json)。

## 开发

```bash
go test ./...
go vet ./...
go build -o bin/api ./cmd/api
```

修改 SQL 查询后重新生成数据库访问代码：

```bash
go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.27.0
sqlc generate
```

清 SQL + RedisStream 重建：

```bash
sudo -u postgres dropdb hsoj
sudo -u postgres createdb hsoj
sudo -u postgres psql hsoj -f db/schema.sql > /dev/null
sudo -u postgres psql hsoj -f db/seed.sql > /dev/null
sudo pkill -x judge-worker
redis-cli -n 0 DEL oj:judge:jobs oj:judge:results oj:judge:dead
redis-cli -n 0 --scan --pattern "oj:idempotency:*" | xargs -r redis-cli -n 0 DEL
```

## 文档

- [架构与接口约定](./docs/structure.md)
- [开发约束](./docs/development-constraints.md)
- [域与权限模型](./docs/domain-authorization.md)
- [OpenAPI](./api/openapi.yaml)
- [前端文件模块更新提示词](./docs/frontend-file-storage-prompt.md)
- [前端题面编辑更新提示词](./docs/frontend-problem-statement-prompt.md)
- [前端评测配置与提交更新提示词](./docs/frontend-judge-v3-prompt.md)
- [数据库结构](./db/schema.sql)
- [评测消息协议](./api/judge-protocol.schema.json)
- [评测机实现提示词](./docs/judge-backend-prompt.md)
- [错误码目录（前端本地化用）](./docs/error-codes.md)
- [前端语言列表与在线 IDE 更新提示词](./docs/frontend-ide-languages-prompt.md)
- [前端高级搜索与翻译更新提示词](./docs/frontend-translation-search-prompt.md)
