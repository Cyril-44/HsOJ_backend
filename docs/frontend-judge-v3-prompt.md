# 前端评测配置与提交更新提示词（协议 v3）

后端已把题目评测配置（typeConfig）类型化，并为通信题引入双份源码提交。请依据 `api/openapi.yaml` 更新题目编辑页与提交页。沿用现有样式、鉴权和 reCAPTCHA，不需要感知评测机协议（那是后端与评测机之间的 Redis/MinIO 契约）。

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

- `communication.mode`：`dual_source`（两份代码两个 main，用户提交两份源码）或 `single_source`（一份代码两个函数，题目提供 harness）。
- `single_source` 必须提供 `communication.harness`（harness.cpp）；`dual_source` 带上 harness 会被拒绝。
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

## 展示侧

- 题目详情已返回解析后的 `typeConfig`（原样 JSON）。可在题面页提示：
  - interactive/communication："本题交互/通信，评测时由 interactor 编排"；
  - `headers` 非空：列出可 `#include` 的文件名；
  - `wrap` 非空：提示"提交的代码会被包裹编译"；
  - 通信双源：提示需提交两份代码。
- checker/interactor/harness 源码属于题目机密，**不要**在题面页展示给非题目管理者。

## 错误处理

- typeConfig 校验失败统一 400 `invalid_input`：请检查未知键、text/fileId 二选一、testlib checker 缺 source、interactive 缺 interactor、communication 缺 mode、single_source 缺 harness、header 名不合法或重复。
- 提交 400 且带 `partnerSource` 时优先提示双源要求；不带时提示"本题不需两份代码"。
