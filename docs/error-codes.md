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
