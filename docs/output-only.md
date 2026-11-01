# 提交答案题

每个测试点在 `config.submissionFile` 指定需要提交的文件名，例如
`answer1.out`。留空时按已发布数据在所有 Subtask 中的顺序生成
`answer1.out`、`answer2.out`……。多个测试点可以比较同一份提交文件。
文件名区分大小写，只允许 ASCII 字母、数字、下划线、点和连字符，
最长 128 字符，禁止目录与连续两个点。提交文件列表来自已发布测试数据，
草稿修改后需要再次发布才会更新。

提交页按文件名显示选项卡。用户可以逐项输入、一次导入多份文件，
或者导入包含全部所需文件的 ZIP。ZIP 文件放在根目录。
导入在浏览器中完成，通过校验后覆盖同名选项卡；失败保留原有内容。
导入文件保留完整字节；只读预览最多 1024 字节，“重新输入”明确替换原文件。
需要提交空文件时，可以导入空文件或选择“使用空文件”。

`POST /submissions` 和 `POST /contests/{id}/submit` 都接受一次
`multipart/form-data` 请求，一次 reCAPTCHA 验证覆盖整批文件：

- `metadata`：JSON 字符串，包含普通提交的 `problemSlug` 或比赛提交的
  `problemLabel`；可选 `teamId`、`openSource`、`reason`。
- `answers`：重复文件字段，原文件名必须逐一匹配题目要求，不得缺少、重复或多余。
- 不传 `language`、`source` 或 `partnerSource`；不依赖题目的编程语言列表。
- 每文件上限 64 MiB，合计 128 MiB，最多 1000 份；ZIP 在浏览器解包后发送。

完整文件以 UUID 对象保存，PostgreSQL 提交记录保存文件名、UUID、校验和、
字节数和最多 1 KiB 的 UTF-8 预览。详情遵循原有源码可见权限；列表不带预览。
重测复用原始答案对象，使用最新发布的题目配置与测试数据，新增评测修订，保留已有历史。
如果新数据增加或改名了提交文件，旧提交中缺失该文件的测试点直接判为 WA，
其他测试点正常评测；不会补造空文件，也不会中止整批重测。新提交仍须提供全部指定文件。

Worker 的 `tests[].submission` 引用对应文件表中的 `source` 类 UUID；
留空表示原提交没有该答案文件，该点判 WA。真正提交的空文件仍有 UUID，按正常比较处理。
提交答案任务没有程序 `sources`，不编译用户答案。
题目与传统题共用 `typeConfig.checker`：`default`、`token` 或 `testlib` SPJ。
`expectedOutput` 必填；`input` 可选，供 SPJ 读取。SPJ 获得对应测试点的输入、
用户提交文件和标准答案，复用传统题的编译、资源限制与隔离流程。
