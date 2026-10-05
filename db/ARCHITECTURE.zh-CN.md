# HsOJ 数据库架构说明（中文版）

> 对象：PostgreSQL 业务库 `hsoj`（4 个 schema / 7 张表）+ MinIO 对象桶 `hsoj-files`。
> 本文描述**运行时真实数据流**与表结构，以及备份/恢复策略。
> 表结构真源：[schema.sql](schema.sql)；英文概览：[README.md](README.md)。

## 一、总览：三层存储

```
                ┌─────────────────────────────────────────────┐
                │              Go API 服务器（内存态）           │
                │  auth / domain / content / problem / judge    │
                └───────┬──────────────┬───────────┬──────────┘
                        │ 文档快照       │ 实体快照    │ 文件字节
                        ▼              ▼           ▼
     ┌────────────────────────┐ ┌─────────────┐ ┌──────────────┐
     │ store.service_state    │ │state.entities│ │ MinIO 桶      │
     │ auth/domain/content    │ │problem/judge │ │ hsoj-files    │
     │ 每服务一行 JSONB 文档    │ │translate/llm │ │ testdata/xx   │
     └────────────────────────┘ │ 每实体一行    │ │ assets/xx     │
                                └─────────────┘ └──────┬───────┘
                                 ▲ 注册表（哪些文件、    │
                                 │ 属于谁、多大）        │
     ┌──────────────────────────┴───────────────────────┴──────┐
     │ storage.files / file_versions / drives / drive_nodes      │
     └──────────────────────────────────────────────────────────┘
     ┌──────────────────────────────────────────────────────────┐
     │ auth.users：内存用户目录的关系镜像（外键目标）               │
     └──────────────────────────────────────────────────────────┘
```

**关键认知**：题目/提交/域/权限等业务数据**不在**关系表里，而在两个快照层
（`state.entities`、`store.service_state`）。关系表只有账户镜像与文件注册表。

## 二、运行时真实数据

| 位置 | 内容 |
| --- | --- |
| `state.entities` (service=problem) | 题目、修订链、测试数据修订、草稿历史、题库/题型/标签字典 |
| `state.entities` (service=judge) | 提交（含修订链、源码、任务索引）、评测工件注册 |
| `state.entities` (service=translate / llm) | 翻译任务记录 / LLM 配置 |
| `store.service_state` | auth（账户目录+验证码日志）、domain（域/成员/角色/比赛）、content（帖子/评论）各一行 JSONB 文档 |
| `auth.users` | 用户关系镜像（启动时 + auth 变更时由内存目录同步） |
| `storage.files` (category=testdata/problem_file/userdata/assets) | 文件注册表（字节在 MinIO） |
| MinIO 桶 `hsoj-files` | `testdata/{uuid}`、`assets/{uuid}`、`userdata/{uuid}` 等对象字节 |

写入路径：API 请求 → 内存服务变更 → 实体标脏 → **后台单 flusher**（2 秒节奏 +
请求通知）批量 UPSERT 进 `state.entities`；失败自动重排队重试，不丢数据。
文件：API → MinIO PutObject + `storage.files` 插行（即时，不经快照层）。
恢复路径：启动时逐行加载 `service_state` 文档与 `entities` 实体重建内存态，
再从 `storage.*` 重建文件注册表。

## 三、Schema 清单（4 schema / 7 表）

### 快照层（2 表）

| 表 | 用途 |
| --- | --- |
| `state.entities` | 实体级检查点：`(service, entity_type, entity_id)` 主键，`data` JSONB。problem/testdata/catalog/submission/artifact/翻译任务/LLM 配置都在这里 |
| `store.service_state` | 整服务文档检查点：auth、domain、content |

### 账户镜像（1 表）

`auth.users`：内存账户目录的关系镜像，供 `storage.*` 外键指向；
列与 `internal/auth` 的账户字段一一对应（role 为 `auth.user_role` 枚举）。

### 文件存储（4 表）

| 表 | 用途 |
| --- | --- |
| `storage.files` | 文件注册表：类别（testdata/userdata/assets/problem_file）、属主、题目 slug、对象键、大小、sha256、软删除 |
| `storage.file_versions` | 个人云盘文件的历史版本（`registry_file_id` 指向当时的注册表行） |
| `storage.drives` / `storage.drive_nodes` | 个人云盘（每用户一个 drive、平铺节点） |

注册表文件（测试数据/题面文件/资源）不属于任何云盘；字节一律在 MinIO，
库内只有元数据。

## 四、备份与恢复

| 脚本 | 覆盖 | 输出 |
| --- | --- | --- |
| `db/backup_problems.sh` | **仅题目**：problem+translate 实体、testdata/assets/problem_file 文件注册表、用户镜像、（可选）MinIO testdata/assets 对象 | `db/backups/problems-<时间戳>/`（TSV+列清单+restore.sh） |
| `db/backup_full.sh` | **全量**：整库 + 角色定义 + 行数清单 +（可选）MinIO 全桶 | `db/backups/full-<时间戳>/`（pg_dump custom 格式） |

```sh
./db/backup_problems.sh                 # 题目备份
./db/backup_full.sh                     # 全量备份
SKIP_MINIO=1 ./db/backup_full.sh        # 跳过对象镜像（默认装了 mc 才镜像，
                                        # 否则生成对象清单与手工同步命令）
# 恢复题目（目标库先执行 db/schema.sql）：
cd db/backups/problems-<时间戳> && ./restore.sh
# 恢复全量：
createdb hsoj2 && pg_restore -d hsoj2 --no-owner --no-privileges \
  db/backups/full-<时间戳>/full-*.dump
```

两脚本均从 `config.yaml`（gitignored）或 `DATABASE_URL` 环境变量取连接串，
不落密钥进仓库；`db/backups/` 已 gitignore。题目备份的恢复走暂存表 +
`ON CONFLICT DO NOTHING`，可重复执行。

**务必理解**：文件字节在 MinIO，不在 PostgreSQL。只备份数据库而不同步对象桶，
恢复后文件不可下载。没有 `mc` 时备份内附 `object-keys.txt`（精确对象清单）与
同步命令模板。

## 五、演进约定

- 数据库仍处 pre-release：改 `schema.sql` 后**删库重建**（`db/rebuild.sh`），
  不引入迁移层；schema.sql 必须与线上实际结构保持一致。
- 后续若把 problem/judge 从 `state.entities` 迁入关系表，schema 与备份脚本
  需同步调整。
- 所有业务主键为 UUID；题目正文不落固定列，多语言分支随修订走 JSONB。
