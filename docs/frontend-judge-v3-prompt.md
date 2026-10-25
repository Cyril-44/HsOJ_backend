# 前端评测配置与提交更新提示词（协议 v3，含读者投影与比赛端点）

后端已把题目评测配置（typeConfig）类型化，为通信题引入双份源码提交，并新增了读者投影与比赛内题目读取端点。请依据 `api/openapi.yaml` 更新题目编辑页、题目页与提交页。沿用现有样式、鉴权和 reCAPTCHA，不需要感知评测机协议（那是后端与评测机之间的 Redis/MinIO 契约）。

## typeConfig：按题型渲染表单

`typeConfig` 是严格类型对象，**未知键会被 400 拒绝**。每个代码资产都是 `{text: "..."}`（内联文本）或 `{fileId: "<uuid>"}`（已上传文件，走现有 `/files` 上传）二选一，不要同时给。

### traditional / output_only（可选 checker）

```json
{
  "checker": {"kind": "testlib", "source": {"text": "#include \"testlib.h\"\n..."}}
}
```

- `checker` 可省略（默认内置比对）。
- `kind`：`default`（内置比对）| `token`（忽略空白）| `testlib`（自定义 checker.cpp）。
- 仅 `testlib` 必须提供 `source`；其他 kind 带上 source 会被 400 拒绝。
- 建议在编辑器中以 C++ 代码框呈现 checker 源码，或提供"上传 checker.cpp"按钮（fileId 形态）。

提交答案题按 `ProblemDetail.submissionFiles` 生成输入选项卡，支持逐个或多文件导入、根目录 ZIP 导入；超出 1 KiB 仅预览，提交完整原文件。提交使用一次 multipart 请求（`metadata` JSON 字符串与多个 `answers` 文件），不传语言和源码。测试点可设置 `config.submissionFile`，缺省按发布顺序生成 `answerN.out`。详见 `docs/output-only.md`。

### interactive（必填 interactor）

```json
{
  "interactor": {"fileId": "…"},
  "headers": [{"name": "lib.h", "source": {"text": "…"}}],
  "wrap": {"prepend": {"text": "#include \"lib.h\"\n"}}
}
```

- `interactor` 必填：testlib 兼容 interactor.cpp（text 或 fileId）。
- 旧字段 `interactor.entrypoint` 已废除。

### communication（必填 interactor + mode）

```json
{
  "interactor": {"text": "…"},
  "communication": {"mode": "dual_source"}
}
```

- `communication.mode`：`dual_source`（两份代码两个 main，用户提交两份源码）、`single_source`（一份完整程序只运行一次，按普通交互题处理）或 `shared_source`（一份完整程序运行两次）。
- 前两种模式每点只启动一个 interactor，使用独立的 A/B 管道，A 进程结束后才启动 B；同源码模式只编译一次。第三种使用普通交互协议，可选链接 harness，但仍只执行一次。
- `communication.interactors` 按三种 mode 保留独立文件，切换只启用目标文件；各模式的包装片段和 harness 引用保留，只有当前模式的配置进入任务。
- 测试点与完成进度返回 A/B 独立 CPU 耗时，`timeMs` 等于两者之和；详情展示 A、B 和总和。
- 旧字段 `participants` 已废除。

### headers 与 wrap（所有题型可用）

- `headers`：数组 `[{name, source}]`。`name` 是纯文件名（如 `lib.h`，不能含 `/`、`..`），不得重复。这些文件会放到编译目录里供用户代码 `#include`。
- `wrap`：`{prepend?, append?}` 至少一项。片段会在编译时拼接到用户源码前后。

## 提交接口变更

`POST /submissions`（及比赛 `POST /contests/{contestId}/submit`）新增可选字段：

```json
{
  "problemSlug": "comm-1",
  "language": "cpp17",
  "source": "int main(){ /* main 端 */ }",
  "partnerSource": "int main(){ /* partner 端 */ }"
}
```

- 仅当题目是 `communication` 且 `mode=dual_source` 时：`partnerSource` **必填**（1 字节–1 MiB）。
- 其他任何题型带 `partnerSource` 会被 400 拒绝——前端请在非双源通信题隐藏第二个编辑器。
- 提交页对通信双源题显示两个并排代码编辑器（"主程序 / 伙伴程序"），其余题型保持现状。
- `language` 取值仍是 `python3` / `go` / `cpp17`。

## 读者投影：typeConfig 两种形态

非题目管理者的读取响应（`GET /problems`、`GET /problems/{slug}`、`GET /problems/{slug}/revisions`）中 `typeConfig` 是**安全投影**（schema `ProblemTypeConfigReader`）：

```json
{
  "checker": {"kind": "testlib"},
  "communication": {"mode": "dual_source"},
  "headers": ["lib.h"],
  "wrap": {"prepend": true, "append": false}
}
```

- 没有任何 `text`/`fileId` 字段——这是服务端保证，前端无需（也不能）自行隐藏源码。
- 题目管理者（编辑页）拿到的仍是完整配置（schema `ProblemTypeConfigFull`）。
- 前端按 `typeConfig.communication.mode` 决定一个/两个编辑器；`headers` 为文件名数组，直接列出；`wrap.prepend/append` 布尔值用于"代码会被包裹编译"提示。
- 编辑器回显：管理端编辑时读到的 checker/interactor 等资产是 `{fileId}`（服务端已把内联文本归一化为文件），显示"已上传文件"占位即可，允许重新上传或粘贴新文本替换。

## 比赛内题目读取（新端点）

比赛引用的私有题不能走普通 `GET /problems/{slug}`（会 404）。新增：

```
GET /contests/{contestId}/problems/{problemLabel}
```

- 返回 `{contestId, label, points, maxSubmissions, problem}`，其中 `problem` 就是读者投影后的题目详情（题面 + 提交配置投影）。
- 授权：需比赛可见 + 已报名选手（观察员不行）；选手仅限比赛进行中；比赛管理员与平台管理员不限窗口。
- 前端流程：比赛题目页优先调用该端点；成功后用 `problem.currentRevision.typeConfig`（投影）决定单/双编辑器，用 `problem.currentRevision.locales` 渲染题面。未报名（409 `not_registered`）显示报名引导；未开始（403 `contest_not_running`）显示倒计时并禁提提交。
- 提交仍走 `POST /contests/{contestId}/submit`（不变）。

## 展示侧

- 题目详情已返回投影或完整 `typeConfig`。可在题面页提示：
  - interactive/communication："本题交互/通信，评测时由 interactor 编排"；
  - `headers` 非空：列出可 `#include` 的文件名；
  - `wrap` 非空：提示"提交的代码会被包裹编译"；
  - 通信双源：提示需提交两份代码。
- checker/interactor/harness 源码属于题目机密：读者响应里根本没有这些字段，管理端也不要外传。

## 错误处理

- typeConfig 校验失败统一 400 `invalid_input`：请检查未知键、text/fileId 二选一、testlib checker 缺 source、interactive 缺 interactor、communication 缺 mode、header 名不合法或重复。
- 提交 400 且带 `partnerSource` 时优先提示双源要求；不带时提示"本题不需两份代码"。
- 代码资产上传（checker.cpp/interactor.cpp/harness/头文件/wrap 片段）必须用 `category=testdata` 且带 `problemSlug`；`assets` 分类的文件会被 typeConfig 校验拒绝（400）。

通信题六类文件、记录截断及直接错误信息见 [两阶段通信协议](communication.md)。
