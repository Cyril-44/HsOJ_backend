# 前端题面编辑更新提示词

请依据后端 `api/openapi.yaml`，更新题目创建、编辑、展示、多语言切换及历史版本恢复页面。沿用现有样式、鉴权和 reCAPTCHA，不要将题面展示样例与评测测试点混在一起。

## 多语言规则

- 分支名自由命名且在同一修订内唯一；language 可选 `zh-CN`、`en-US`。每个分支都有独立的 title、statementMode 和题面内容。
- 每个分支的标题都必须非空，只有空白字符也视为空。前端将输入框标红并提示，保存时定位到无标题分支；后端拒绝整次请求并返回 400。
- 编辑中的空标题草稿应保留全部内容，不得在序列化时静默省略分支，也不得把清空标题解释为删除。
- 删除分支应显式操作，至少保留一个分支；历史版本不变。题面板块删除前应在删除按钮下方确认，取消保留原内容。
- 修改一个分支使用 `POST /problems/{slug}/branches` 或 `PATCH /problems/{slug}/branches/{branch}`，请求体仍包含 branch。`PATCH /problems/{slug}` 的 branches 是整组替换，不是增量合并。

## 四种题面模式

在每种语言编辑区提供以下选择，字段名为 `statementMode`：

### 标准模板：`standard`

按固定顺序编辑和展示：题面、输入格式、输出格式、样例、约定。

```json
{
  "locale": "zh-CN",
  "title": "两数之和",
  "statementMode": "standard",
  "statement": "给定两个整数，计算它们的和。",
  "inputSpec": "一行两个整数。",
  "outputSpec": "输出它们的和。",
  "samples": [
    {"input": "1 2\n", "output": "3\n", "explanation": "因为 **1 + 2 = 3**。"},
    {"input": "-1 1\n", "output": "0\n"}
  ],
  "constraints": "所有输入整数均在 $[-10^9, 10^9]$ 内。"
}
```

statement、inputSpec、outputSpec、constraints 和 explanation 都是 Markdown；样例 input/output 是纯文本，必须提供，但允许空字符串。保留空格、换行和末尾换行，不要 trim，不要按 Markdown 渲染样例输入输出。支持添加、删除和拖动排序多个样例，解释为可选字段。旧数据没有 statementMode 时按 standard 处理；缺少 samples/constraints 时使用空值。

### 整篇 Markdown：`markdown`

使用一个 Markdown 编辑器，完整内容存入 statement，展示时不自动补“输入格式”等固定板块。

```json
{"locale":"zh-CN","title":"完整题面","statementMode":"markdown","statement":"## 背景\n\n正文……\n\n## 样例\n\n……"}
```

该模式不要提交 inputSpec、outputSpec、samples、constraints、pdfFileId 或 sections 的旧内容。

### 完整 PDF：`pdf`

1. 使用已有 `POST /files` 上传：`category: "assets"`、`contentType: "application/pdf"`、`contentBase64: "不含 data URL 前缀的标准 base64"`。
2. 取响应 `data.id`，保存为题面的 pdfFileId。
3. 一个 PDF 文件表示完整题面，允许多页；不要把 PDF 路径或下载 URL 存入题面。

```json
{"locale":"zh-CN","title":"PDF 题面","statementMode":"pdf","pdfFileId":"<已上传的 assets PDF UUID>"}
```

后端会拒绝不存在、已删除、非 assets 分类或 Content-Type 不是 application/pdf 的引用。PDF 上传沿用文件 API 的 JSON 体积限制，不支持分片。

预览时通过 `fetch('/files/{id}/raw', {headers: {Authorization: 'Bearer …'}})` 获取 Blob，用 Blob URL 配合 PDF 阅读组件展示，并在替换或卸载时 revoke。assets 下载免 CAPTCHA，但仍需登录；不要直接把需要 Bearer 的 raw URL 放进 iframe/embed，也不要改为访问 MinIO。保留项目已有的安全渲染策略。

### 自定义板块：`custom`

提供按顺序排列的板块编辑器。每个板块的上方和下方都可插入板块，也支持拖动排序和删除。至少保留一个板块，数组顺序就是展示顺序；不要按类型重新分组或排序。

板块支持三类：

- `markdown`：可选 title + markdown 正文。
- `pdf`：可选 title + pdfFileId，上传与鉴权规则同完整 PDF。
- `sample`：可选 title + sample 对象，含 input、output、可选 explanation；重复插入可形成多个样例。

```json
{
  "locale": "zh-CN",
  "title": "自定义题面",
  "statementMode": "custom",
  "sections": [
    {"type":"markdown","title":"题目背景","markdown":"放在正文上方的背景。"},
    {"type":"markdown","title":"题目描述","markdown":"描述……"},
    {"type":"pdf","title":"补充说明","pdfFileId":"<已上传的 assets PDF UUID>"},
    {"type":"sample","title":"样例 1","sample":{"input":"1\n","output":"2\n","explanation":"可选解释"}},
    {"type":"markdown","title":"约定","markdown":"约束……"},
    {"type":"markdown","title":"提示","markdown":"放在最下方的提示。"}
  ]
}
```

同一个板块不要混传其他类型字段；例如 sample 板块不能同时发送 markdown 或 pdfFileId。顶层 title 必填，板块的 title 仅是可选展示标题，留空不会禁用板块。

## 模式切换与保存

不同模式的有效字段不能混用，后端会返回 400，不会静默丢弃正文。切换模式时前端可以保留各模式本地草稿，但保存只发送当前模式字段。

标准模板切换到自定义时，可以按“题面、输入格式、输出格式、各个样例、约定”的顺序转换为对应板块，再允许在前后插入背景或提示。整篇 Markdown 可转换为一个 Markdown 板块，PDF 可转换为一个 PDF 板块。不要在没有用户意图时自动覆盖其他模式已有草稿。

创建题目支持两种形状：

```json
{
  "slug": "sum",
  "typeCode": "traditional",
  "locales": [
    {"locale":"zh-CN","title":"两数之和","statementMode":"standard","statement":"描述……"},
    {"locale":"en-US","title":""}
  ]
}
```

也兼容原有单语言顶层 locale/title/statement 等字段，并支持新增 statementMode 等字段；不要把两种形状混在同一个请求中。题目元数据、时间/内存限制、域归属等保持原有接口语义。

题面写请求继续使用原有 v3 action `problem_write`，带 Authorization、X-Recaptcha-Token；写重试沿用 Idempotency-Key。PDF 文件上传为 assets，不需要 CAPTCHA。修改会创建新 revision，恢复操作调用原有 revision restore API 并填写 reason，完整恢复语言、模式、板块顺序及样例内容。不要覆盖或删除旧 revision。

## 验收

覆盖空标题标红、保存定位到无标题分支、任一分支标题为空时前后端拒绝保存且保留正文和历史；最后一个分支不可移除；四种模式保存后刷新保持一致；多个样例解释可选且空白不变；板块删除确认与取消、上方/下方插入及拖动排序；中文与英文使用不同模式；PDF 上传、带登录凭据预览、失效引用报错；修改与历史恢复；旧版题面按标准模式正常展示。
