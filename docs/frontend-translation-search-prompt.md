# 前端更新提示词：高级搜索 / 题目翻译（LLM）/ 操作主体展示 / 匿名面收敛

后端新增了题目高级搜索、LLM 驱动的题目翻译队列、元数据操作主体字段，并收紧了匿名访问面。依据 `api/openapi.yaml` 更新；沿用现有鉴权与错误码本地化（`docs/error-codes.md`）。

## 1. 高级搜索（GET /problems 新参数）

题库页搜索框升级为高级模式，以下参数可任意组合（AND 语义）：

| 参数 | 说明 |
| --- | --- |
| `q` | 大小写不敏感子串：匹配 slug、任意语言标题、标签名 |
| `difficulty` | **整数评级，越大越难**；`0` = 未评级（缺省）。非法/负值 400（details.field=difficulty） |
| `tags` | 逗号分隔标签名，全部命中才显示（AND），大小写不敏感 |
| `domainId` / `ownerId` / `bankId` | 既有过滤，保持不变 |

UI 建议：搜索框旁加"高级"展开面板（难度下拉 + 标签多选）；`q` 仍可单独使用。结果为空时显示"无匹配题目"。

## 2. 题目翻译（任意登录用户可用，双向）

题目页对**缺失语言**提供"翻译此语言"按钮（题目编辑器里对已存在语言也可用，需带 `overwrite`）。**方向任意**：只要源语言标题非空、目标语言缺失即可——en-US → zh-CN 和 zh-CN → en-US 都支持，源语言自动选择。

1. 发起：`POST /problems/{slug}/translate`，body `{"targetLocale": "zh-CN", "overwrite": false}`。
   - 202 返回任务对象 `{id, status: "pending", actor, ...}`；
   - 409：目标语言已存在（提示改用 overwrite 或直接编辑）；
   - 503：翻译服务未配置（仅管理员可见配置入口时提示联系管理员）。
2. 轮询：`GET /translate/tasks/{taskId}` 直到 `status` 变为 `done` / `failed`。
   - `done`：刷新题目详情，新语言即出现。翻译范围包括：语言标题、各板块标题
     （如 Statement → 题面）、正文 markdown 与样例解释；**样例输入输出保持原样**；
   - `failed`：展示 `error` 字段并提供重试。
3. **主体归属**：翻译产生的修订以**发起翻译的用户**为作者（`createdBy` = 操作人），
   `reason` 标注 `translated from <source> (task <id>)`。历史时间线上按普通修订展示，
   作者就是翻译发起人。
4. `overwrite: true` 会覆盖已有语言内容（产生新修订，旧版本在历史中）——确认弹窗必须说明这一点。

## 3. 管理端：LLM 接入（/admin/llm）

平台管理员设置翻译用的 OpenAI 兼容服务：

- `GET /admin/llm` → `{provider, baseUrl, model, apiKey}`（apiKey 脱敏为 `sk-1****abcd`）；
- `PUT /admin/llm` → `{provider, baseUrl, model, apiKey}` 四项全部必填，403 非管理员。

UI：设置页新增"翻译服务"卡片：Base URL（如 `https://api.openai.com/v1`）、Model、API Key（密码框，保存后回显脱敏值）。

## 4. 操作主体展示（元数据）

标签/难度等元数据**不产生修订**，因此元数据自带操作主体字段：

```json
{"metaUpdatedBy": "<uuid>", "metaUpdatedAt": "..."}
```

- 元数据编辑区（标签/难度旁）显示"最后由 <用户名> 于 <时间> 修改"（用户名用 id 查
  `/users/{id}/profile`，需登录）。
- 翻译与所有修订类历史的作者字段（`createdBy` / `updatedBy`）同样展示为用户链接。
- 任何历史/元数据的操作主体一定是一个 user uuid。

## 5. 匿名访问面收紧

未登录用户**只能**访问首页题目列表（`GET /problems` 及首页所需的 banks/types/tags 枚举）、
健康检查与 i18n 启动数据。以下页面未登录一律跳转登录页：

- `/users`（用户目录）、`/users/{id}/profile`（个人主页）——现在需要登录；
- `/domains/{domainId}`（团队/域主页）——现在需要登录；
- 其余页面本来就需要登录。

前端路由守卫相应调整：上述页面在未登录时进入登录流程，登录后回跳原页。

## 7. 题目难度改为整数（破坏性变更）

`difficulty` 从字符串枚举改为**整数，越大越难**；`0` 表示未评级（缺省，创建时可不传）。

- TopCoder 题库约定：**1 = Div2 1（最简），2 = Div2 2，3 = Div2 3（= Div1 1），4 = Div1 2，5 = Div1 3（最难）**；
  导入器已按此写入。
- 展示：题目页/列表直接显示数字徽标（如"难度 4"），可自行映射文案与配色；
  0 或缺省显示"未评级"。
- 编辑：`PATCH /problems/{slug}/meta` 与创建题目的 `difficulty` 均为整数，
  负数 400；不再接受 easy/medium/hard 字符串（旧字符串提交会 400）。
