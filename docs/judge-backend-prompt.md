# Judge worker implementation prompt

Use this prompt when asking a separate evaluator/judge-backend agent to
implement the external judge worker against the API contract in this
repository. 仓库内的旧桩 worker（`cmd/judge-worker`）已删除；评测机是完全独立部署的进程。

---

你是 HsOJ 的评测后端实现者。请只实现 Worker 侧文件拉取、编译、执行、评测和结果发布，不连接业务数据库，不暴露 HTTP 业务接口，不接受用户 shell 命令，也不直接修改任何 API 内存/数据库状态。严格遵循 `docs/development-constraints.md`、`docs/structure.md`、`internal/judge/protocol.go` 和 Redis Stream 消息格式。API 与 Worker 共用 [JSON Schema](../api/judge-protocol.schema.json)。每种 `message_type` 仅使用当前定义，变更时同步更新两端和回归测试。

## 输入队列

- API 按优先级将任务放入 `JUDGE_JOBS_STREAM` 对应的 `:ready` 和 `:payloads`。Worker 领取时写入任务流并通过消费者组读取。
- 消息使用 `message_type=judge.job` 和 `payload`。后者是 `judge.Job` 对象的 JSON，严格检查未知字段。队列回执 `admission_id` 只用于恢复中断的投递。
- 无法解析的任务以 `judge.job_dead_letter` 写入死信流，附带原因和最多 64 KiB 原文。能识别任务时还会发出 `uke` 终态。
- 可识别的任务只有在终态结果成功写入 `JUDGE_RESULTS_STREAM` 后才能 ACK。

## 文件传输

Job 不携带任何服务器本地路径。所有文件以 uuid 文件表 + 对象存储指针交付：

- `storage = {kind:"minio", endpoint, bucket, use_ssl}`：非机密指针。Worker 用**自己的** MinIO 凭据（环境变量/配置注入，绝不在 job 里）通过 S3 API `GetObject(bucket, object_key)` 拉取。
- `files[] = {id, kind, object_key, sha256, bytes}`：文件表。`id` 即 storage 文件 uuid；`kind ∈ source|input|answer|checker|interactor|harness|header|wrap`；`object_key` 形如 `<uuid>`，与文件 ID 相等。
- 下载后必须校验 `sha256`（64 位小写 hex）与 `bytes`；不匹配按 `system_error` 处理并记录对象 id（不得把内容写日志）。
- 所有 config/测试点引用一律是 `file_id`，worker 不得凭空造路径：引用必须能在文件表中找到且 `kind` 匹配。

## 必须支持的题型（job.config）

1. `traditional`
   - 单源码（`sources = [{role:"main"}]`），逐测试点运行。
   - `config.checker.kind`：`default`（内置比对采用 `LC_ALL=C diff -Z` 的语义，会忽略行末 ASCII 空格、制表符、垂直制表符、换页符和 CR，并允许最后一行省略 LF。额外空行、行首或行内空白及非 ASCII 字符仍计入差异，诊断采用 Testlib 风格，例如 `ok ...` 和 `wrong answer on line …, word …`）、`token`（忽略全部空白）、`testlib`（编译 `checker.source` 引用的 testlib 兼容 checker.cpp，参数与退出码按 testlib 惯例：inf/ans/out 文件 + `_pc`/`_pe`/pts）。
   - 每个测试点通常有 `input` 与 `answer`（均可缺省，缺省即空输入/空答案）。
2. `interactive`
   - 必有 `config.interactor`（testlib 兼容 interactor.cpp，文件 kind=interactor）。
   - interactor 与用户进程以管道交互（testlib 交互惯例：interactor 读 stdin-inf、写 stdout-用户、ans 文件校验）。
   - 测试点 `input`（作为 inf 输入文件）与 `answer` 可选。
3. `communication`
   - 必有 `config.interactor`（裁判）+ `config.communication.mode`：
     - `dual_source`：`sources` 恰好两份（`main` + `partner`），两份都是完整程序（各有 main），按 A、B 两个独立进程依次运行；一个 interactor 保持内存状态，通过独立管道分别交互，A 退出后才启动 B。
     - `shared_source`：一份完整程序编译一次，在独立沙箱中运行两次。
     - `single_source`：`sources` 恰好一份，按普通交互题只运行一次。可选 `config.communication.harness` 链接函数源码，链接后的程序仍只运行一次。
   - 前两种 interactor 使用标准输入输出与 A 交互，`argv[4]` / `argv[5]` 分别读取 B 输出和写入 B 输入；不再使用阶段编号参数。参见 `docs/communication.md`。
   - A/B 的 CPU 时间单独返回，测试点时间及 CPU 限制按 A+B 计算；B 的墙钟时限从实际启动计算。
4. `output_only`
   - 不编译运行用户程序；`sources` 为空，`tests[].submission` 引用该测试点对应的用户答案文件 UUID（kind=source），与 `answer` 按比对策略判分。
   - 提交页支持按文件名的选项卡输入、多文件和 ZIP 导入；完整内容存入对象，预览最多 1 KiB，重测复用原文件。详见 `docs/output-only.md`。
   - checker 同 traditional（`default`/`token`/`testlib`）。

通用装配能力（所有题型可用）：

- `config.headers[] = {name, file_id}`：把头文件以 `name` 放进编译目录，允许用户代码 `#include "name"`。
- `config.wrap = {prepend?, append?}`（均引用 kind=wrap 文件）：编译前把 prepend 拼在用户源码之前、append 拼在之后（用于强制 include、main 重定义等技巧）。

## 执行安全

- 每个进程使用 isolate 或等价 namespace/cgroup/seccomp 沙箱。
- 禁止外网；文件系统只挂载当前 object 所需内容且只读。
- 限制 CPU、wall time、memory、输出、进程数和并发测试点（`limits` 单位：ms/bytes）。
- 用户源码不能影响其他测试点；每个 case 或逻辑 run 使用干净沙箱。
- 捕获 stdout/stderr/exit code/checker message，但不能把大文件无限制放入结果消息。诊断消息最多 4 KiB，每个文件预览最多 1 KiB。
- 编译产物必须按 job/run 隔离并在终态后清理。

## 结果消息

进度与终态共用 `JUDGE_RESULTS_STREAM`。两者均携带原任务的 `job_id`、`run_id` 和 `attempt`。

- `judge.job_progress` 携带编译或单点进度，阶段为 `compiling`、`compiled`、`case_started` 或 `case_finished`。
- `judge.job_result` 携带最终判定、分数、总时间和峰值内存。API 按 `verdict` 生成状态。正常结果的 `case_count` 与 `case_results` 长度一致，测试点按任务顺序从 1 编号。`uke` 与管理员终止的结果不含测试点。
- 测试点生成的文件只返回 `output_preview`、`feed_preview`、`stage_a_output_preview`、`stderr_preview` 和 `checker_output_preview` 中适用的项。每项包含 `preview`、捕获总字节数 `bytes` 和可选的 `truncated`。预览按 UTF-8 字节截断，最多 1 KiB。
- 编译错误的日志通过 `compile_file` 引用私有对象，包含 UUID、字节数及 SHA-256。诊断文字使用 `message`，比较器诊断使用 `checker_message`。
- 终态分数范围为 0 到 100。API 按题目快照汇总总分，终态写入须幂等。

API 是唯一权限边界。Worker 不能根据 open-source、团队或 admin 做任何授权判断，也不能把源码发给未授权客户端。

## 实现清单

1. Redis 消费循环：XREADGROUP + 死信 + 结果发布后 ACK + 幂等（job_id:attempt）去重。
2. MinIO 拉取器：按文件表下载、sha256/bytes 校验、按 job 隔离的工作目录、终态清理。
3. 执行器：batch（traditional/output_only）、interactive、communication（dual/single）。
4. 装配器：headers 落盘、wrap 拼接、harness 链接、testlib checker/interactor 编译（含编译缓存）。
5. 资源统计、取消、重试、reclaim 和幂等保护。
6. 结构化日志、指标与死信处理，不记录源码/测试数据内容。
7. 集成测试覆盖四种题型、双源/单源通信、headers/wrap、三种 checker、超时、内存超限、输出超限、checker 失败、checksum 不匹配。

通信题参数、阶段计分、交互记录和错误字段以 [两阶段通信协议](communication.md) 为准。
