# HsOJ 数据库架构说明（中文版）

> 对象：PostgreSQL 业务库 `hsoj`（16 个 schema / 97 张表）+ MinIO 对象桶 `hsoj-files`。
> 本文描述**运行时真实数据流**与**契约层设计**的差异，以及备份/恢复策略。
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
     │ storage.files / file_versions / drives / download_policies│
     └──────────────────────────────────────────────────────────┘
     ┌──────────────────────────────────────────────────────────┐
     │ auth.users：内存用户目录的关系镜像（外键目标，3 行）          │
     └──────────────────────────────────────────────────────────┘
```

**关键认知**：线上题目/提交等业务数据**不在** 95 张关系契约表里，而在两个快照层
（`state.entities`、`store.service_state`）。关系契约表是目标形态，目前除
`auth.users` 与 `storage.*` 外基本未启用（行数为 0）。

## 二、运行时真实数据（2026-09 实测）

| 位置 | 内容 | 规模 |
| --- | --- | --- |
| `state.entities` (service=problem) | 题目、修订链、测试数据修订、草稿历史、题库/题型/标签字典 | 11,980 行 / 103 MB |
| `state.entities` (service=judge) | 提交（含修订链、源码、任务索引）、评测工件注册 | 332 行 |
| `state.entities` (service=translate / llm) | 翻译任务记录 / LLM 配置（1 行） | 11 行 |
| `store.service_state` | auth / domain / content 三服务的整包 JSONB 文档 | 各 1 行 |
| `auth.users` | 用户关系镜像（启动时 + auth 变更时由内存目录同步） | 3 行 |
| `storage.files` (category=testdata) | 测试数据文件注册表（字节在 MinIO） | 665,653 行 |
| `storage.files` (category=userdata) | 个人云盘文件 | ~332 行 |
| MinIO 桶 `hsoj-files` | `testdata/{uuid}`、`assets/{uuid}` 等对象字节 | 66 万+ 对象 |

写入路径：API 请求 → 内存服务变更 → 实体标脏 → **后台单 flusher**（2 秒节奏 +
请求通知）批量 UPSERT 进 `state.entities`；失败自动重排队重试，不丢数据。
文件：API → MinIO PutObject + `storage.files` 插行（即时，不经快照层）。
恢复路径：启动时逐行加载 `service_state` 文档与 `entities` 实体重建内存态，
再从 `storage.*` 重建文件注册表。

## 三、Schema 清单（16 组）

图例：✅ 运行时使用　📋 契约预留（结构已定，暂无数据）

### 快照层与状态（2 schema，3 表）

| 表 | 用途 | 状态 |
| --- | --- | --- |
| `state.entities` | 实体级检查点：`(service, entity_type, entity_id)` 主键，`data` JSONB。problem/testdata/catalog/submission/artifact/翻译任务/LLM 配置都在这里 | ✅ 核心 |
| `store.service_state` | 整服务文档检查点：auth（用户/会话目录）、domain（域/成员/角色）、content（帖子/评论） | ✅ 核心 |
| `auth.users` | 用户关系镜像，供各处外键（storage.files.created_by 等）指向 | ✅ |

### 认证与身份 auth（7 表）📋 除 users 外预留

`users`（✅ 镜像）、`sessions`（刷新会话）、`identities`（外部身份绑定）、
`login_events`、`profile_revisions`（资料修订历史）、`recaptcha_policies`、
`recaptcha_verifications`。运行时会话/资料实际活在 auth 文档快照里。

### 权限 iam（7 表）📋

`roles`、`subject_roles`、`permissions`、`role_permissions`、`user_permissions`、
`domain_user_permissions`、`resource_grants`（题目级授权）。运行时权限在
domain 文档 + problem 实体内。

### 域与工作区 domain / workspace（12 表）📋

`domain.domains/members/blacklists/join_requests/role_permissions`、
`workspace.workspaces/personal_workspaces/team_workspaces/teams/team_members/
invitations/members`。团队域、个人域的成员关系运行时在 domain 文档内。

### 题目 problem（19 表）📋 全部预留（真实数据在 entities）

`problems`、`revisions`、`problem_revisions`、`revision_type_configs`、
`revision_events`、`current_revision_integrity_violations`、`banks`（题库）、
`type_definitions`（题型）、`tags`/`problem_tags`（标签字典）、`problem_sets`/
`problem_set_items`（题单）、`locales`（多语言）、`components`/
`component_contents`/`component_files`（分板块题面）、`files`、
`sample_groups`/`sample_cases`（样例）。

### 评测 judge（12 表）📋 全部预留（真实数据在 entities）

`submissions`、`submission_revisions`、`jobs`（Redis Streams 任务在库内的账本）、
`runs`、`case_results`、`languages`（语言目录）、`judge_specs`（时空限制定义）、
`language_limits`、`testdata_revisions`、`testcase_groups`、`testcases`、`events`。

### 文件存储 storage（9 表）✅ 运行时使用

| 表 | 用途 | 状态 |
| --- | --- | --- |
| `files` | 文件注册表：类别（testdata/userdata/assets）、属主、对象键、大小、sha256、软删除 | ✅ 核心 |
| `testdata_download_policies` | 测试数据下载策略（按文件、带修订历史） | ✅ |
| `drives` / `drive_nodes` / `file_versions` / `file_revision_events` | 个人云盘（节点树、版本、还原） | ✅ |
| `uploads` / `upload_parts` | 分片上传会话（临时态） | 📋 |
| `file_permissions` | 文件级授权 | 📋 |

注意：`files.drive_id` 可空 —— 注册表文件（测试数据/资源）不属于任何云盘；
字节一律在 MinIO，库内只有元数据。

### 比赛 contest（5 表）📋、内容 content（4 表）📋、社区 community（7 表）📋

`contest.contests/revisions/problems/participants/invitations`；
`content.posts/post_revisions/comments/comment_revisions`；
`community.discussions/discussion_revisions/discussion_posts/…/favorites/follows/
votes`。运行时比赛配置在 domain 文档，帖子/评论在 content 文档。

### 其它 chat（3）📋、clipboard（3）📋、i18n（3）📋、audit（4）📋

聊天室/消息/成员；剪贴板文档与分享；国际化命名空间与翻译；管理操作审计、
实体修订审计、事件流、HTTP 请求日志。

## 四、备份与恢复

| 脚本 | 覆盖 | 输出 |
| --- | --- | --- |
| `db/backup_problems.sh` | **仅题目**：problem+translate 实体、testdata/assets 文件注册表、下载策略、用户镜像、（可选）MinIO testdata/assets 对象 | `db/backups/problems-<时间戳>/`（TSV+列清单+restore.sh，约 136 MB） |
| `db/backup_full.sh` | **全量**：整库 16 schema + 角色定义 + 行数清单 +（可选）MinIO 全桶 | `db/backups/full-<时间戳>/`（pg_dump custom 格式，约 107 MB） |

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

- 数据库仍处 pre-release：改 `schema.sql` 后**删库重建**（`psql -f db/schema.sql`
  再 `db/seed.sql`），不引入迁移层；schema.sql 必须与线上实际结构保持一致
  （本文档落地时已同步 `auth.users` 的 5 个 profile 列与 `storage.files` 的
  `checksum_sha256`/`deleted_at`/可空 `drive_id`）。
- 快照层与契约层并存：后续把 problem/judge 从 `state.entities` 迁入关系表时，
  备份脚本需同步调整过滤范围。
- 所有业务主键为 UUID；题目正文不落固定列，多语言板块随修订走 JSONB。
