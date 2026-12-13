# 判题与竞赛上传限制

本文汇总判题相关 API 的实际接收边界。通用个人文件、个人云盘、压缩包解压及外链导入域名、HTTPS/DNS/代理规则见 [`upload-limits.md`](./upload-limits.md)。这里的 KiB/MiB 均按二进制单位计算（`1 MiB = 1,048,576` 字节），代码里的 `len(string)` 按 UTF-8 字节数计。

## 普通、官方竞赛与虚拟竞赛提交

以下 API 共用提交解码器：`POST /submissions`、`POST /contests/{contestId}/submit` 和 `POST /contests/{contestId}/virtual/{virtualId}/submit`。官方与虚拟竞赛使用相同代码和 multipart 答案上传规则。

| 内容 | 当前限制与行为 |
| --- | --- |
| 普通代码 | `source` 必须非空，最多 1 MiB。JSON 请求没有专用 `MaxBytesReader`；业务校验限制源代码字节数。 |
| 双源通信代码 | 主源和 `partnerSource` 各自最多 1 MiB；主源与副源是否同时提供由 `dual_source` 模式决定。 |
| 输出型答案文件 | 只允许 multipart：一个 `metadata` 文本字段（最多 16 KiB JSON）以及 1–1,000 个 `answers` 文件。文件名必须是安全的普通文件名、不得重复，且必须与题目当前要求的输出文件名集合完全一致。每个文件最多 64 MiB，全部答案合计最多 128 MiB。 |
| multipart 请求体 | 最多 `MaxAnswerTotalBytes + 1 MiB`（129 MiB），其中单文件、总文件内容、数量仍分别受上列限制；超限或格式错误会拒绝整次提交。 |
| 幂等键 | `/submissions`、官方竞赛提交、虚拟提交与竞赛批测均启用幂等中间件。带 `Idempotency-Key`（最多 255 字节）时，请求体还受幂等缓存读取上限约束：普通/官方/虚拟提交为 2 MiB，批测为 `contest_batch.max_upload_bytes + multipart_overhead_bytes`（默认 1 GiB + 16 MiB）；超过 2 MiB 的批测请求体会暂存到临时文件计算指纹，不在内存中缓冲。批测同键同请求会在 10 分钟内重放成功或 4xx 响应，同键不同请求冲突，处理中重复请求冲突。 |

输出型提交的文件数量受题目要求文件数约束，即使数量未达 1,000 也必须提交完整集合。源代码和答案文件不会互相替代。

## 临时提交与临时文件

`POST /submissions/temporary/files` 上传或导入用户文件，`POST /submissions/temporary` 创建临时判题。临时文件仅供上传者使用，并不进入题目文件空间。

### 文件接收 API

- JSON 请求体受 `max_metadata_bytes` 限制（默认 64 KiB），只接受 `url` 与可选 `name`，或最多 32 项的 `urls` 数组，二者只能选一种。
- multipart 总请求体最多 130 MiB（128 MiB 内容预算加 2 MiB 封装余量）。每个原始 `files` 部分最多读取 128 MiB；非 ZIP 文件经解析后最多 64 MiB，每个 ZIP 成员解压后也最多 64 MiB。一个请求展开后的文件最多 1,064 个、合计最多 128 MiB。重复文件名、路径名、目录、链接和非普通 ZIP 成员均拒绝。
- `.zip` 仅按大小写不敏感扩展名识别。ZIP 压缩字节受 multipart 请求体限制；展开内容仍受每文件、总字节数和成员数限制。ZIP 中任一不合规文件会使整个上传请求失败，不会静默跳过。
- URL 导入沿用通用导入单文件 200 MiB 上限；若下载内容是 ZIP，再按上述临时 ZIP 展开限制处理。最多 32 个 URL，每项可指定文件名。

### 临时判题元数据

`POST /submissions/temporary` JSON 请求体最多 8 MiB。源代码可直接放在 `source`（非空，最多 1 MiB），或通过 `sourceFileId` 引用上传文件，必须且只能选一种。`files` 为文件元数据数组，至少 2 项、最多 1,064 项；每个对象必须属于当前用户且不超过 64 MiB，源文件、输入/答案数据、checker/interactor 与头文件合计不超过 128 MiB（inline source 也计入总量）。

- 每个临时源文件最多 1 MiB；`checker.cpp`、`interactor.cpp` 和每个 `.h`/`.hpp` 也最多 1 MiB，头文件最多 32 个。
- 最多 500 个测试用例。传统题每个用例必须同时有 `.in` 与 `.out`/`.ans`；交互题需 `.in`，并按题型配置 interactor。
- 测试输入/答案文件名必须成对且唯一；上传文件名只能是普通文件名。默认时限 1,000 ms、内存 262,144 KiB；允许时限 100 ms 至题目时限上界，内存 1,024 KiB 至 8,388,608 KiB。

## 在线 IDE 运行与判题资产

`POST /problems/{slug}/ide/run` 接收 JSON `{language, source, input, expectedOutput?}`；`source` 必须非空且最多 1 MiB。样例输入及可选预期输出没有单独的字节数校验，执行输出预算为 1 MiB。该 handler 没有独立的 HTTP 请求体上限，不能把源代码 1 MiB 上限理解成整个 JSON 请求体上限。

判题资产（checker、interactor、header/wrap）通过题目文件树上传，再由题目配置引用：

- `POST /problems/{slug}/files` 最多 500 个文件，全部文件内容合计最多 200 MiB；multipart 请求体最多 204 MiB（200 MiB 加 4 MiB 表单封装）。一个 multipart 请求可以包含路径字段，每个路径字段最多 4,096 字节；同一批相对路径必须唯一。
- `POST /problems/{slug}/files/import` 接收 URL JSON 并下载一个文件，内容最多 200 MiB。服务端导入受管理员当前域名策略控制，且整个请求共享最长 24 小时的上传/排队/下载/保存时限。
- 题目判题配置中的 inline checker/interactor/header/wrap 文本每项最多 1 MiB。资产以文件 ID 引用时，受其上传入口及题目资产权限/类别规则限制。
- 当前没有独立的“问题包 ZIP 导入”API；普通题目文件上传不会自动解压 ZIP。可从问题文件树显式执行 ZIP/TAR 解压，具体解压条目、单文件与总量限制见 [`upload-limits.md`](./upload-limits.md)。
- 临时提交中的 checker/interactor/header 每项限制更小（1 MiB），不应与持久题目资产上传的 200 MiB 文件批次上限混淆。题目配置还会验证资产类型和类型专属字段。

## 竞赛批量测试 ZIP

`POST /contests/{contestId}/batches` 通过 ZIP 上传多个源文件并为竞赛题目排队测试；它不是正式提交，不创建选手账号或排行榜记录。请求可使用 multipart 的唯一 `file` 部分、JSON `{url, name}`，或 `{fileId}` 引用已有文件；JSON 请求体受 `max_metadata_bytes` 限制（默认 64 KiB）；URL 下载、`fileId` 引用与 multipart 上传的原始字节总量均受 `contest_batch.max_upload_bytes`（默认 1 GiB）限制，且非空。multipart 总请求体最多 `max_upload_bytes + multipart_overhead_bytes`（默认 1 GiB + 16 MiB）。下载与上传的 ZIP 会流式写入临时文件后再解析，不整体驻留内存。

批测的上传、解析和队列上限在 [config.yaml 示例](../config.example.yaml) 的 `contest_batch` 段配置，也可用同名大写 `CONTEST_BATCH_*` 环境变量覆盖，修改后重启 API。前端通过批次列表的 `maxUploadBytes` 获取上传限制。反向代理的请求体上限需覆盖上传总量和表单余量，默认对应 Nginx 的 `client_max_body_size 1040m`。客户端经第三方代理直传时还会受代理限制。下文括号内为默认值。

ZIP 约束由 [`contestarchive.ParseProblems`](../internal/contestarchive/archive.go) 实施：

- 最多 `max_sources`（1,000,000）个符合映射规则、可判题的 `.cpp` 源文件（这是请求接收与队列构造的配置上限，不代表实际每批都能达到）。每个源文件最多 `max_single_source_bytes`（1 MiB）；超限的 `.cpp` 会跳过，不计为合格源，也不计入可读内容预算。未知/多余文件、无法匹配题目或选手、映射无效及重复源文件会安静跳过并在批次日志中记录路径与原因；全是跳过项时也会创建一个立即完成的批次。
- ZIP 目录项总数最多 `3 × max_sources + 1`（3,000,001），包括目录、非源码、被跳过的大 `.cpp` 等所有 entry；这个独立防护上限允许每源文件对应选手目录、源码目录及可选公共 wrapper。超出即拒绝。
- 压缩 ZIP 最多 `max_upload_bytes`（1 GiB）；选中且可映射源文件的展开字节总量最多 `max_source_bytes`（1 GiB）。未选中的源文件、非源码和其他跳过 entry 不计入该预算。ZIP entry 上限、压缩上限、选中源码展开总量、源文件数与每源代码上限彼此独立。
- `.cpp` 扩展名不区分大小写；超大 `.cpp` 是“跳过”，而非使整个归档立即失败。危险路径、压缩包损坏、超过 entry/ZIP/展开预算仍会拒绝整批。允许零字节源码。跳过日志支持 `unsupported_file`、`source_too_large`、`unmatched_problem`、`invalid_layout`、`invalid_contestant`、`duplicate_source`、`ambiguous_contestant` 原因。
- 最多 16 个题目标签/别名用于错误提示；实际选手/题目映射以竞赛配置的题目标签或无歧义别名为准。输出型、双源通信题和未发布测试数据题不支持批测。
- ZIP 路径最多 4,096 字节，匹配可递归探测最多 8 层公共 wrapper；每个选手名最多 120 个 Unicode 字符且不能为空白，忽略大小写后同名的选手被拒绝。每个选手每个题目最多一个源文件。
- 单批所有入队源码合计同样受 `max_source_bytes`（1 GiB）限制；累计计划 testcase 执行次数最多 `max_cases`（1,000,000,000）。两个限制在 ZIP 解析后独立检查。并发限制：每用户 `active_per_owner`（10）、全站 `active_global`（50）个准备中/排队/运行批次；等待准备的批次每用户 `queued_per_owner`（100）、全站 `queued_global`（500）。外链 ZIP 最多合并 `max_archive_urls`（64）个，拼接 manifest 最多 `max_manifest_groups`（256）组、`max_manifest_bytes`（4 MiB）。
- 每个 API 实例使用 `preparation_workers`（2）个后台任务解析批测。详情页最多返回 `active_program_limit`（2,000）条正在评测的程序进度，此项不控制评测机并发数。

目录布局、跳过日志分页与权限流程见 [`contest-batches.md`](./contest-batches.md)。已有部署需由数据库 owner 在原 `contest-batches.sql` 迁移之后应用 `db/migrations/contest-batch-skips.sql`；既有批次的跳过数为 0。

## 超时与重试

文件导入与上传共用 `uploadTimeout = 24h`。multipart `/submissions`、虚拟竞赛提交和竞赛批量测试使用同一 API 请求超时；官方竞赛提交没有 multipart 专用的 24 小时中间件。批测 JSON 请求体默认最多 64 KiB，URL 下载器本身有最长 24 小时的总下载超时，但此 JSON 路由不包裹 multipart 请求超时中间件。超时期间客户端取消或服务器关停仍会取消请求。批量判题创建前会校验权限、竞赛配置与问题映射，且相关更新可能返回冲突，需要重新加载后提交。

幂等缓存只作用于显式挂载 `withIdempotency` 的路由，响应缓存 10 分钟；判题提交的幂等性与 judge-service 自身提交指纹机制相关，不应由此推断所有上传端点都支持同键重放。
