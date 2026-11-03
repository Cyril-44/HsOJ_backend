# HsOJ 当前架构

项目分为三个独立仓库：Vue 前端 `web`、Go API `backend`、Go 评测进程 `judger`。PostgreSQL 是业务状态的唯一来源；MinIO 保存不可变文件内容；Redis Streams 传递评测任务和结果。生产启动要求 PostgreSQL 和 MinIO 可用。

```mermaid
flowchart LR
    Browser[浏览器 / Vue 3 + Pinia] -->|业务 API / 登录续期| API[Go API / Chi]
    Browser -->|操作时验证| Google[reCAPTCHA]
    API -->|验证 Google token| Google
    API -->|查表 / 事务写表| DB[(PostgreSQL)]
    API -->|不可变 UUID 对象| MinIO[(私有 MinIO 桶)]
    API -->|已提交的待发送任务| Redis[(Redis Streams)]
    Redis -->|judge.job| Worker[Go Judger]
    Worker -->|UUID + SHA256 + 字节数校验| MinIO
    Worker --> Sandbox[编译器 / 隔离执行器]
    Sandbox --> Worker
    Worker -->|judge.job_result| Redis
    Redis -->|保存成功后 ACK| API
    API -->|SSE / WebSocket / 查询| Browser
```

## 模块和表

| 模块 | 当前职责 | 数据位置 |
| --- | --- | --- |
| `auth` | 账号、用户资料、登录持久天数、会话轮换和撤销 | `auth.users`、`profile_revisions`、`login_settings`、`sessions`、`account_history` |
| `domain` | 全局域、团队、成员、黑名单、加入方式、权限、比赛和报名 | `domain.*` 中每个实体或关系各占一行 |
| `problem` | 题目目录、正文版本、授权、测试数据草稿与发布版本 | `problem.*`；版本和授权分别存表 |
| `content` | 博客、评论、讨论、楼层、版本及操作记录 | `content.*` |
| `judge` | 提交、重测版本、结果、评分快照、幂等记录和可靠发送 | `judge.*`；待发送任务为 `outbox` 行 |
| `translate` | 翻译配置、队列、运行租约和结果历史 | `translate.config`、`translate.tasks` |
| `storage` | UUID 文件登记、题目文件快照、个人网盘目录与整盘操作历史 | `storage.files`、`problem_file_revisions`、`problem_file_entries`、`drives`、`drive_operations`、`drive_operation_entries` |
| `audit` | 按类别查看日志、事务变更历史和冲突检查回滚 | `audit.events`、`audit.row_history` |

复杂正文和配置使用类型明确的 JSONB 值，实体、关系和版本各占自己的行。不存在整服务状态文档、启动时恢复业务缓存或后台 checkpoint。业务操作读取所需行，用本次调用的临时对象完成校验，再将变化与历史一并提交；这些临时对象不跨请求保存。测试 fixture 可独立验证纯业务规则，不构成生产存储路径。

个人网盘在 PostgreSQL 保存稳定目录/文件条目身份、整盘当前快照头和不可变操作前后快照；
对象内容按 UUID 不可变保存，复制条目可以引用同一对象。删除只移除当前目录引用，历史仍
可选择性恢复。恢复只合并选中的文件或目录到最新快照，保留无关的新内容，名称冲突必须
显式选择覆盖。分享固定创建时选中的对象集合，撤销/重新启用追加分享修订；匿名下载每次
检查密码、过期和撤销状态。

```mermaid
sequenceDiagram
    participant U as 浏览器
    participant A as API
    participant B as 业务规则
    participant D as PostgreSQL
    U->>A: 修改内容 / 权限 / 团队 / 比赛
    A->>A: 身份、权限、验证码、原因检查
    A->>D: 开启写事务
    D-->>B: 本次操作的实体与关系
    B->>B: 校验并计算变化
    B->>D: 保存变更行与原始/新值历史
    B->>D: 写入分类日志
    D-->>A: COMMIT 成功
    A-->>U: 成功响应
    Note over A,D: 失败则回滚；没有成功响应后的异步保存
```

业务写事务目前通过数据库锁串行协调，便于保持权限关系和版本一致。后续可在保留一致性检查的前提下缩小锁范围；列表查询也可进一步把更多筛选和分页下推到 SQL。当前没有业务缓存兜底。

## 登录持久化

刷新 Cookie 位于 `/`，支持 `/api` 反向代理路径，使用 HttpOnly、SameSite=Lax，生产环境启用 Secure。默认 30 天，平台管理员可配置 1–3650 天；配置变化保留版本，恢复历史配置会追加新版本。新设置作用于之后签发或轮换的刷新会话。

刷新会话按 token 哈希查表。轮换事务提供 30 秒的并发宽限，同一旧 token 在宽限内返回同一后继；用于这一过程的后继凭证在数据库中加密保存。退出会撤销整条后继链。改密码、改邮箱和封禁会撤销该用户已有会话。

前端自动续期并合并同一页面的刷新请求，跨标签协调刷新；短暂网络失败保留现有登录状态。文件请求也采用同样的续期方式，退出或切换账号会使旧文件响应失效。

## 验证码与批量下载

登录、注册使用 V2。业务内容读取、搜索和列表、提交/编辑、测试数据及用户文件下载采用 V3；会话续期和实时结果轮询不申请验证码。题面图片等 assets 的登录下载维持豁免，避免图片渲染反复验证。

```mermaid
sequenceDiagram
    participant U as 浏览器
    participant G as reCAPTCHA
    participant A as API
    U->>G: 业务操作时 execute(action)
    G-->>U: 一次性 Google token
    alt 内容 / 搜索 / 文件预览读取
      U->>A: POST /security/recaptcha/{action}
      A->>G: 验证 token 一次
      A-->>U: 60 秒只读凭证
      U->>A: 并发 GET + X-Recaptcha-Proof
      Note over U,A: 凭证绑定用户、action、IP 和 Host，仅适用同类 GET
    else 提交 / 编辑 / 下载
      U->>A: 本次请求 + X-Recaptcha-Token
      A->>G: 验证本次 token
    end
```

前端不预热或周期性囤积 Google token。同一用户、同一读取 action 的并发请求共享一次凭证交换；写入和下载不能使用该凭证。

批量下载使用 `POST /files/download-batch`，最多 500 个 ZIP 条目、总内容 200 MiB。前端发送选中文件 ID 或尚未保存的文本，一次验证码、一次下载请求。后端先验证全部文件权限、文件名和体积，再完成 ZIP，成功后才发送响应；任一条目失败都不会返回部分压缩包。

## 文件对象与网盘历史

MinIO 桶内键严格为文件 UUID，等于文件登记 ID；分类、题目和文件名留在 PostgreSQL。API 与 judger 都验证这一约定。没有 category 目录，也没有 `v1` 等版本目录。文件对象不可覆盖或物理删除；题目文件由完整题目草稿/发布版本管理，个人网盘历史保存树快照。

个人网盘每个文件和目录有稳定的树条目身份。一个上传批次或目录操作在单个事务里追加一次操作记录与完整的操作后快照；空目录也作为条目保留。删除只从当前树移除引用，旧快照和不可变对象仍在。恢复操作从某次操作的 `before` 或 `after` 快照中选择文件/目录，并合并进最新树；不会抹去无关的新内容，目标路径冲突需要显式选择替换。复制会生成新的树条目身份，并在同一所有者的网盘内复用不可变对象。

题目测试数据仍使用题目工作区的完整草稿/发布模型。题目文件树操作写入对应草稿，保留 case 引用保护；发布仍由原子整题发布流程完成。历史测试数据引用继续指向原 UUID，不会被新上传影响。下载经过 API 权限检查，不暴露 MinIO 凭证或预签名地址。

```mermaid
flowchart TB
    Head[当前个人网盘树] --> Operation[不可变操作记录]
    Operation --> Snapshot[完整目录快照]
    Snapshot --> F1[文件 UUID A]
    Snapshot --> F2[文件 UUID B]
    F1 --> O1[MinIO 对象 A]
    F2 --> O2[MinIO 对象 B]
    Delete[从当前树删除] --> Operation
    Restore[选择历史条目恢复] --> NewHistory[追加新的完整快照]
    NewHistory --> Head
    Problem[题目测试数据] --> ProblemRevision[整题草稿 / 发布修订]
```

## 历史和回滚

权限、题目编辑、团队、博客和比赛均有独立日志类别。日志不按条数裁剪；数据库拒绝改写或删除历史行，业务表也禁止物理删除。

平台管理员通过 `/admin/operations` 查询事务操作，并调用 `/admin/operations/{changeId}/rollback` 回滚。回滚会逐行检查当前数据是否仍等于原操作的结果：有后续修改则返回 409；检查通过才在同一个事务内恢复并记录新的回滚操作。题目、博客等内容仍提供各自的版本恢复；评测回滚使用新增重测版本。

## 题面翻译

翻译任务从数据库读取完整源分支，保留题面模式、板块顺序、样例输入输出和 PDF 引用。
模型一次处理全部可翻译文字；样例数据只作为上下文，不能回写。
Markdown 围栏代码块使用只读占位符，校验后恢复原字节。

```mermaid
flowchart LR
  Queue[PostgreSQL 翻译任务和租约] --> Source[读取并复制完整源分支]
  Source --> Prose[文字字段与只读数据分离]
  Prose --> Model[模型返回结构化文字字段]
  Model --> Validate{字段及代码块完整校验}
  Validate -->|通过| Revision[写入 AI 分支的新修订]
  Revision --> History[题目修订和操作历史]
  Validate -->|失败| Failed[记录失败任务和历史]
```

任一字段缺失、重复、无效，或代码块被遗漏、重复、重排、重新包裹时，整个任务失败，不写题目修订。
同日重译在新修订中更新同名 AI 分支，既有版本和源分支保留。

## 验证入口

每个仓库都有 `ci/run.sh` 和 GitHub Actions 工作流。后端集成验证在独立 `hsoj_ci_*` 数据库中运行，覆盖跨实例读取、刷新并发、隐藏/恢复、日志不可变、可靠任务发送、重启评分和翻译历史。前端验证包含 Chromium 登录续期流程，业务 API 被拦截，不修改真实账号。评测端保留协议、对象完整性、评分、编译和执行器测试。已移除旧 checkpoint 的实现镜像测试和仅打印结果的弱测试。

## 比赛授权与邀请

比赛和题目一样，以不可更改的个人作者为主体。域仅作为授权对象；创建团队比赛时写入明确的团队查看和管理角色编辑规则。全站公开来自根域查看授权，撤回时移除此类授予，保留其余协作。

```mermaid
flowchart LR
  Contest[比赛 / 固定个人作者] --> ACL[当前 ACL 修订指针]
  ACL --> Rules[个人、域、角色集合 / 查看、编辑 / 拒绝优先]
  Rules --> Membership[当前域成员与角色]
  Contest --> Invite[邀请 UUID + 独立密码]
  Invite --> Revision[当前邀请修订 / 密码哈希、禁用、到期]
  Revision --> Acceptance[已接受邀请的登录用户]
  Rules --> Decision[当前请求授权]
  Acceptance --> Decision
  Decision --> Scoped[赛内题面与提交]
  Scoped --> Policy[CSP 编译反馈 / 隐藏测试文件]
  Contest --> History[配置、授权、邀请的不可变历史]
```

邀请不添加团队成员，不绕过明确拒绝。报名只记录参加状态。目录权限、过滤、计数及分页在数据库执行；权限和榜单读取共用事务连接，写事务等待时释放连接，避免占满连接池。历史恢复追加修订，配置恢复不覆盖当前 ACL。
