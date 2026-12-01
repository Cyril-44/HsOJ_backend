# 提交排序、临时测试与目录查询

## 单题提交排序

`GET /submissions?problemSlug=task&page=1&pageSize=50&sort=maxTimeMs:asc,peakMemoryKb:asc`

`sort` 按从左到右的优先级组合 `createdAt`、`score`、`maxTimeMs`（最长单点耗时）、
`totalTimeMs`、`peakMemoryKb`、`codeBytes`、`language`，每项必须指定 `asc` 或 `desc`，
最多七个不重复字段。仅单题查询接受排序；默认仍为提交时间倒序。服务器先应用权限、比赛结果
投影和查询条件，再排序、计数和分页；最终用时间、UUID 倒序打破同值。
未完成、CE/UKE 或比赛尚未公开的指标始终排在末尾，不能由排序推断隐藏值。
重测以当前评测修订为准，不使用旧历史成绩。数据库列表只读取匹配的提交头和
当前评测摘要，不读取源码、编译输出、文件、测试点工件或旧修订。

## 临时提交

`POST /submissions/temporary` 使用一个 multipart 请求：第一个 `metadata` 部分为
JSON（language、source、timeLimitMs、memoryLimitKb、checker、cases），后面是重复的
`files` 部分。每个 case 指定 name、input、answer，文件名必须精确对应。
网页按同名 `.in` 与 `.out`/`.ans` 配对，支持分次选择、替换和空文件；缺少配对时禁用提交。
每文件最多 64 MiB、合计 128 MiB、最多 500 点，源码 1 MiB。
默认 1000 ms / 256 MiB，使用传统 token 或默认比较器。

只创建私有提交及其不可变配置/文件快照，无题面，无题目、题库或测试数据目录记录。
对象归属上传者，MinIO 仍使用 UUID 键。一次验证涵盖整批测试点；幂等指纹包含
代码、设置及测试点内容摘要，重复上传的新 UUID 不导致重复入队。
使用既有 v3 队列、沙箱、实时进度和结果页面。只有本人与平台管理员可查看和重测，
测试数据预览最多 1 KiB。服务重启、文件软删除后的重测仍使用原引用，旧结果完整保留。
“临时”指不进入题库，不表示自动清除历史。

## 目录检查

题目、提交、管理日志原有服务端筛选/分页路径保留。本次将用户、团队、博客、讨论、
比赛、题目回收站、个人云盘、个人主页各资源和团队提交页统一为单页请求；
服务器返回 `items/total/page/pageSize`。团队提交主体过滤为 `subject=all|personal|team`。
翻译队列的进行中筛选和分页也在服务端完成，pending/running 为全队列计数。
题目侧栏的相关比赛通过 `problemSlug` 服务端筛选，避免只过滤一页比赛而漏项。

资源目录页面不再调用 `fetchAllPages` 或本地目录分页。用户选择器也使用服务器页码，团队选择器按关键字查询有界候选。配置目录中的启用项、待上传文件
配对、当前页勾选、测试点树和一份结果中的运行中测试点仍是浏览器内的工作集操作。
另有后台权限表的角色、日期、覆盖状态筛选仍作用于服务器返回的当前页；标签候选弹窗仍在候选目录内排序和过滤。这些不属于全量业务记录拉取，但不能称所有筛选均在服务端。

服务端执行筛选不等于所有模块已 SQL 分页：题目/用户有直接 SQL 路径；其他部分
仍由服务器按请求读取业务记录后筛选分页，不存在跨请求业务缓存。

## 验证

- `go test -race ./...`：排序优先级、缺失指标、隐藏成绩、配对上传、权限及重测。
- `bash ci/postgres.sh`：隔离数据库验证真实 SQL 投影、分页、当前修订、幂等、持久化及历史。
- `BROWSER_RECAPTCHA_SITE_KEY=fixture bash ci/browser/run.sh ci/browser/temporary-submissions.mjs`
  （web 模块）：多字段/翻页请求、测试点完整字节、失败保留、一次请求一次验证和目录单页搜索。
