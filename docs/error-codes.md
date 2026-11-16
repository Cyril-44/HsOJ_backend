# HsOJ 错误码目录

后端所有错误响应统一为 `{data: null, meta: {requestId}, error: {code, message, details?}}`。
前端以 `code` 为键做本地化（省带宽）；`message` 是给开发者的英文说明，不直接展示给用户；
`details` 是可选的定位信息（见下）。

## details 约定

- `{"field": "<请求字段名>"}` — 单字段错误；
- `{"fields": ["a", "b"]}` — 多字段缺失/格式错误；
- `{"field": "...", "reason": "pattern"|"length"|"range"|"format"}` — invalid_input 细分；
- 其他 code 可能携带自己的 details（如 `permission_hierarchy_violation` 的 `userIds`）。

## 通用码

| code | HTTP | 场景 | details |
| --- | --- | --- | --- |
| `invalid_input` | 400 | 请求体/参数不合法 | field/fields/reason |
| `unauthorized` | 401 | 未登录、凭据无效或过期 | — |
| `forbidden` | 403 | 已登录但无权限 | — |
| `not_found` | 404 | 资源不存在或无权看见（不区分） | — |
| `request_too_large` | 413 | 请求体超限 | — |
| `internal_error` | 500 | 服务端内部错误 | — |
| `storage_error` | 5xx | 文件存储后端故障 | — |

个人网盘树操作使用 `drive_revision_conflict` (409) 表示 `expectedRevision` 已过期，
`operation_id_conflict` (409) 表示同一 operationId 被用于不同请求，`path_exists` (409)
表示目标名称冲突（仅显式 `replace: true` 可覆盖），`invalid_destination` (400)
表示目录循环或无效目标。恢复请求的 `source` 选择操作前或操作后的快照；恢复会把
所选文件/目录合并到当前树，保留无关当前内容，冲突仍需显式覆盖。

## 认证/会话

| code | HTTP | 场景 |
| --- | --- | --- |
| `invalid_credentials` | 401 | 登录邮箱/密码错误，或 currentPassword 不正确（details.field=password） |
| `email_exists` | 409 | 注册邮箱已存在 |
| `rate_limited` | 429 | 验证码失败次数过多，稍后重试 |
| `recaptcha_required` | 403 | 缺少 X-Recaptcha-Token |
| `recaptcha_failed` | 403 | 验证码校验失败（action/分数/域名不匹配） |
| `recaptcha_unconfigured` | 503 | 服务端未配置验证码 |
| `recaptcha_unavailable` | 503 | 验证码服务不可达 |

## 幂等

| code | HTTP | 场景 |
| --- | --- | --- |
| `invalid_idempotency_key` | 412 | Idempotency-Key 长度不合法 |
| `idempotency_key_reused` | 409 | 同 key 不同请求体 |
| `idempotency_in_progress` | 409 | 同 key 请求仍在处理中 |

## 外链导入

外链导入（包括个人网盘、题目文件和临时提交文件）只接受 HTTPS URL，域名必须匹配当前平台管理员配置的导入根域名；根域名同时匹配自身和以点分隔的子域名。空配置禁用导入。每次抓取固定使用当时的规则检查初始 URL、服务端重写 URL 和每次重定向。服务端解析 DNS，并仅连接/隧道到已验证的公网 IP 字面量；代理失败不会降级为直连。错误响应不得包含代理 URL、凭据或代理错误文本。

| code | HTTP | 场景 |
| --- | --- | --- |
| `import_invalid_url` | 400 | URL 协议/主机不符合当前规则，或重定向目标不符合规则 |
| `import_html_page` | 400 | 下载响应是网页而非文件 |
| `import_not_found` | 404 | 上游文件不存在或已失效 |
| `import_forbidden` | 403 | 上游拒绝下载 |
| `import_rate_limited` | 429 | 上游限流 |
| `import_too_large` | 413 | 文件超过导入上限 |
| `import_unreachable` | 502 | DNS、连接、超时或下载中断 |
| `import_upstream_error` | 502 | 上游服务错误或其他不可接受响应 |

配置和域名管理接口见 [configuration.md](configuration.md) 与 OpenAPI。域名设置变更的过期基准版本返回 `history_conflict` (409)。

## 题目/测试数据

| code | HTTP | 场景 |
| --- | --- | --- |
| `slug_exists` | 409 | 题目或题库 slug 已存在 |
| `remote_bank_unavailable` | 422 | 远程题库暂不可用 |
| `invalid_problem_revision_state` | 500 | 题目当前修订指针损坏 |
| `draft_conflict` | 409 | 测试数据草稿版本冲突（expectedVersion 过期），重新拉取后重试 |
| `reason_required` | 400 | 特权写操作缺少 reason |

## 评测/提交

| code | HTTP | 场景 |
| --- | --- | --- |
| `judge_unavailable` | 503 | 评测队列不可用（如对象存储未配置） |

## 域/团队/比赛

| code | HTTP | 场景 |
| --- | --- | --- |
| `domain_blacklisted` | 403 | 用户在该域被永久拉黑 |
| `join_closed` | 403 | 团队不接受加入 |
| `not_registered` | 409 | 需要先报名比赛 |
| `already_registered` | 409 | 重复报名 |
| `contest_not_running` | 403 | 比赛不在进行窗口内 |
| `submission_limit_exceeded` | 403 | 达到该题提交次数上限 |
| `scoreboard_hidden` | 403 | 榜单未公开 |
| `permission_hierarchy_violation` | 403 | 成员管理越权（details.userIds 列出目标） |
| `rank_insufficient` | 403 | 操作者军衔不足 |
| `promotion_requires_super_admin` | 403 | 提升为管理员需要更高权限 |
| `owner_immovable` | 403 | 团队所有者不可被移除，需先转让 |
| `conflicting_masks` | 400 | allow/deny/clear 权限位重叠 |
| `discussion_locked` | 403 | 讨论已锁定 |
| `contest_submission_required` | 403 | 已报名的赛题必须从比赛入口提交；普通提交和在线运行不可绕过赛制 |
| `contest_submission_locked` | 429 | 真罚时暂时禁止再次提交本题，`details.until` 为结束时间；其他题目不受影响 |

Contest invitations return `invitation_unavailable` (404) when disabled, expired or missing, `invitation_password_invalid` (403) for an incorrect password, and `rate_limited` (429) after ten failed checks per user/invitation in five minutes. Invitation and ACL writes use `revision_conflict` (409) for stale expected revisions; `forbidden` (403) protects permission administration.

个人文件分享使用 `not_found` (404) 隐藏撤销、过期和不存在的能力链接，
`invalid_share_password` (403) 表示密码不匹配，`rate_limited` (429) 表示分享密码
尝试受限。网盘分享密码为 8–72 UTF-8 字节；重新启用不会延长有效期。未设密码的
链接下载也要求 `file_download` CAPTCHA，但允许匿名访问。单文件下载和 ZIP 下载都只提供有界内容。
