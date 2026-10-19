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

题目页支持 en-US → zh-CN、zh-CN → en-US，以及同语言润色。目标语言已存在时也可重译。使用用户当前打开的分支作为源分支；省略源分支时后端自动选择有标题的非 AI 分支。

1. 发起：`POST /problems/{slug}/translate`，body `{"targetLocale": "zh-CN", "sourceBranch": "English"}`。
   - 202 返回任务对象 `{id, status: "pending", actor, ...}`；
   - 400：目标语言无效或指定的源分支不存在；
   - 429：非管理员每小时最多发起三个任务；
   - 503：翻译服务未配置（仅管理员可见配置入口时提示联系管理员）。
2. 轮询：`GET /translate/tasks/{taskId}` 直到 `status` 变为 `done` / `failed`。
   - `done`：刷新题目详情，显示新的 AI 分支。保留源题面的模式、板块类型、数量和顺序；
     翻译题目标题、板块标题、正文、输入输出说明、约束与样例解释。
     **样例输入输出由后端原样复制**，包括空字符串、空格和末尾换行；PDF 引用不变。
     Markdown 围栏代码块使用只读占位符保护，并由后端原样恢复。
   - `failed`：展示 `error` 字段并提供重试。返回内容缺失或无效时不会写入题目版本。
3. **主体归属**：翻译产生的修订以**发起翻译的用户**为作者（`createdBy` = 操作人），
   `reason` 标注 `AI translated from <sourceBranch> to <targetLocale> (task <id>)`。历史时间线上按普通修订展示，
   作者就是翻译发起人。
4. 产物分支名为 `AI-中译英-YYYYMMDD`、`AI-英译中-YYYYMMDD` 或 `AI-中润色-YYYYMMDD` 等。
   同方向同日重译会在新修订中替换同名 AI 分支，旧版本保留在历史中；源分支保持不变。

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
