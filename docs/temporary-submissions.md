# 临时提交与比较方式

临时提交只支持传统题和交互题，数据及结果仅本人和平台管理员可见，
不会创建题目、题面或云盘节点。重测复用提交时固定的配置和文件 UUID。

| 文件 | 用途 |
| --- | --- |
| 一份选手代码，如 `main.cpp` | 由语言选择器指定执行语言，源码最多 1 MiB |
| `1.in`、`1.out` 或 `1.ans` | 按同名主干配对；传统题必须有答案 |
| `checker.cpp`（可选） | testlib 特殊比较器，最多 1 MiB |
| `interactor.cpp` | 交互题必需，最多 1 MiB；答案文件可省略 |
| `.h`、`.hpp`（可选） | 编译头文件，最多 32 份、每份 1 MiB |

普通比较采用 `LC_ALL=C diff -Z` 的语义，会忽略行末 ASCII 空格、制表符、垂直制表符、换页符和 CR，并允许最后一行省略 LF。额外空行、行首或行内空白及非 ASCII 字符仍计入差异，诊断采用 Testlib 风格，例如 `ok ...` 和 `wrong answer on line …, word …`。
提供 checker 源码时自动改为特殊比较；按词比较等其他规则应写入 checker。
题目配置在文件列表的 `checker.cpp` 项编辑、上传或清除源码，不再选择比较算法。

交互器沿用 testlib 参数：`argv[1]` 输入，`argv[2]` 交互器结果文件，
`argv[3]` 答案。没有 checker 时由交互器退出码/分数判定；提供 checker 时，
只有交互成功后才检查交互器写入 `argv[2]` 的完整文件，checker 使用普通
`registerTestlibCmd` 的输入、实际结果、答案三个参数。预览和交互记录不代替判题文件。

## 接口顺序

1. `POST /submissions/temporary/files`：multipart `files` 可多选，`urls` 是
   `[{"url":"https://…","name":"optional.cpp"}]` 的 JSON 字符串。
   同一批只做一次验证码验证，可直接上传或从允许的临时文件站导入 ZIP。
   ZIP 只接受无目录的普通文件，拒绝路径、链接、重复名和超限内容。
2. 使用响应中的 `fileId` 调用 `POST /submissions/temporary`，JSON 示例：

```json
{
  "typeCode": "traditional",
  "language": "cpp/17",
  "sourceFileId": "<main.cpp 的 UUID>",
  "timeLimitMs": 1000,
  "memoryLimitKb": 262144,
  "files": [
    {"name": "main.cpp", "fileId": "<UUID>"},
    {"name": "1.in", "fileId": "<UUID>"},
    {"name": "1.out", "fileId": "<UUID>"}
  ]
}
```

代码和测试数据全部通过文件引用提交；不接受内联源码和比较算法选项。
最多 500 个测试点，数据每份最多 64 MiB，整批最多 128 MiB。
前端静态预览和编辑器预览均为只读、每文件最多 1 KiB，执行读取完整文件。
创建失败保留已上传引用和幂等键；上传失败保留本地待传文件及链接供重试。
