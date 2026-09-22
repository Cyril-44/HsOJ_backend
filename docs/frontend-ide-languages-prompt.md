# 前端更新提示词：每题语言列表（语言/版本/编译选项）+ 语言模板 + 在线 IDE

后端已把题目语言模型升级为**每题钉死的语言列表**，TopCoder 题库的每道题自带
各语言的模板代码，并已提供在线 IDE 后端端点。请依据 `api/openapi.yaml` 更新
提交页与在线 IDE 页面。

## 1. 每题语言列表（两级选择器：语言 → 版本）

`GET /problems/{slug}`（详情）返回 `languages` 数组：

```json
{
  "languages": [
    {"language": "cpp", "version": "11", "options": "-O2", "template": "#include <bits/stdc++.h>\n..."},
    {"language": "cpp", "version": "17", "options": "-O2", "template": "..."},
    {"language": "java", "version": "8", "template": "public class CandyBowlGame {...}"},
    {"language": "pascal", "version": "fpc", "template": "{$mode objfpc}..."}
  ]
}
```

- **提交与 IDE 只能用列表内的 language/version 组合**，其他一律 400。
- 两级选择器：第一级去重 `language`（cpp/java/pascal/...），第二级为该语言下
  的 `version` 列表（如 cpp → 11/14/17/20/23；java → 8/11/17/21/25）。
- `options` 是**服务端钉死的编译选项**（展示为只读徽标即可，如 "O2"），不提供
  用户编辑入口；提交请求里也不传它（后端下发评测机）。
- 列表页（`GET /problems`）的 `languages` **没有 template 字段**（省流量）；
  模板只在详情接口返回。
- 普通题（无 `languages` 字段或空数组）保持旧语义：`python3` / `go` / `cpp17`。

## 2. 模板回填

- 提交页与 IDE 的代码编辑器：选中语言/版本后，若该条目有 `template` 且编辑器
  为空（或用户点了"重置为模板"），用 `template` 预填。
- 用户切换语言/版本时：编辑器为空 → 自动填入对应模板；已有修改 → 弹确认
  （"切换语言将替换代码？"），避免覆盖用户代码。
- TopCoder 题的模板是**完整可编译的 class 骨架**（已含方法签名与默认返回值），
  用户只需填方法体；**不要**再包一层或要求用户写 main。

## 3. 在线 IDE（题目页 → 进入 IDE）

页面布局：左侧题目面板（复用题面渲染：custom 板块/标准模板均按现有题面组件），
右侧 IDE。IDE 区域：

1. **语言选择**：与提交页同源（`problem.languages` 两级选择器）。
2. **代码编辑器**：进入时用所选语言的 `template` 预填。
3. **测试点标签页**：从题面的样例板块自动生成——custom 模式下是
   `sections` 中 `type=="sample"` 的板块（按顺序"样例 #1…"），标准模板下是
   `samples` 数组。每个标签页的"输入"可编辑（预填样例输入）。
4. **运行**：`POST /problems/{slug}/ide/run`，body
   `{language, source, input}`（language 用 language/version 引用，input 为
   编辑后的输入文本）。后端同步执行（最长等 60s），返回：

   ```json
   {"data": {"jobId": "...", "runId": "...", "verdict": "wrong_answer",
             "stdout": "{1,2,3}", "stderr": "...", "compileError": ""}}
   ```

   - `stdout` 已按 TopCoder 记法格式化（能解析成平铺值列表时输出
     `{1,2,3}`；解析不了原样返回）——直接展示。
   - `stderr` 单独展示（等宽字体，红/灰色区）。
   - `verdict == "compile_error"` 或 `compileError` 非空：展示编译错误面板，
     不展示输出区。
   - 请求进行中禁止重复点击；超过 60s 前端可提前提示超时并允许重试。
5. **权限**：IDE 需要登录；语言必须在题目 `languages` 列表内（400 会返回
   `invalid_input`）。

## 4. 提交页联动

- 提交请求不变：`POST /submissions`（`language` 传 language/version 引用）；
  比赛提交同理。双源通信题的 `partnerSource` 规则不变（TopCoder 题不涉及）。
- 语言门禁失败（400）时提示"该题不支持所选语言"，并回退到列表第一个条目。

## 5. 错误处理

- 复用 [docs/error-codes.md](./error-codes.md) 的 code 本地化；
  `invalid_input` 的 `details.field/fields/reason` 拼在文案后。
- IDE 503（评测队列不可用/超时）：提示"评测服务暂时不可用，请稍后重试"。

## 6. 评测结果徽标映射（verdictCode）

`verdictCode` 枚举见 openapi `SubmissionVerdict`。推荐展示：

| verdictCode | 文案（zh-CN） | 徽标色 |
| --- | --- | --- |
| accepted | 通过 | 绿 |
| wrong_answer | 答案错误 | 红 |
| time_limit_exceeded | 超出时间限制 | 黄 |
| memory_limit_exceeded | 超出内存限制 | 黄 |
| output_limit_exceeded | 超出输出限制 | 黄 |
| runtime_error | 运行时错误 | 紫 |
| compile_error | 编译错误 | 灰（附 compileOutput 面板） |
| system_error | 系统错误 | 深灰（提示联系管理员） |
| **uke** | 未知错误（Unknown Error） | 黄（评测机无法判定的异常结果，建议重测） |
| **dependency_failed** | 依赖子任务未通过 | 橙（子任务依赖门控，见题目依赖配置） |
| skipped | 已跳过 | 灰 |
| pending | 评测中 / 排队中 | 蓝（轮询或 SSE 刷新） |

- 历史 worker 的自由文本 verdict 前端做归一化兼容（如 TLE→time_limit_exceeded），
  新枚举以后端返回为准。
- UKE（uke）与 system_error 的区别：uke 表示评测机完成了评测但结果未知/异常，
  system_error 表示评测基础设施故障。两者都建议提供"重新评测"入口（有权限时）。
