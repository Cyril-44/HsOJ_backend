# 评测机 TopCoder class 支持（v3 协议增量提示词）

后端已全权包装 TopCoder 语义，评测机只需按通用 batch 流程处理新题型 `tc_class`
与两个新执行器 `java`/`pascal`，不需要理解 TopCoder 规则。

## job 变化

- `problem_type: "tc_class"`：用户提交是一个 class（C++/Java/Pascal），
  从 stdin 读参数行、调用 solution、输出返回值。评测流程与 traditional 完全
  一致：编译 → 单进程运行 → stdout 与 `answer` 文件按 `config.checker`
  比对（default = 内置比对，忽略行末空白）。
- `config.grader`（可选 file_ref）：题目自带 harness 时出现，编译时把
  grader 文件与用户源码一起编译（C++）/ 一起提交（Java/Pascal 同目录）。
  缺省时 worker 必须使用内置 per-language harness，约定：
  - 用户源码是唯一 solution；C++: `class XXX { public: <ret> <method>(<params>); };`
    worker 生成 `main()`：从 stdin 按行读参数（TopCoder `{a,b}` 记法反序列化），
    反射式调用不可行 → **worker 需要按题面的 Method signature 生成调用代码**。
    signature 已在导入时写进题面 markdown（Definition 段），且存储在
    problem 的 typeConfig.graderSignature（后端 TODO：由导入脚本附带）。
  - Java: 用户提交 `class XXX { public <ret> <method>(...) }`，worker 生成
    调用类（反射或生成源码均可）。
  - Pascal: 无 class 语义，TopCoder 的 Pascal 提交是函数单元 —— worker 与
    C++ 同法处理。
  - 输入格式：stdin 每行一个参数，TopCoder 记法（`{1,2,3}`、`"str"`、整数…）；
    worker 只需把行原样传给 harness 的反序列化器（内置 harness 自带）。
- `language`: 新增 `java` 与 `pascal`；`language_version`: java 为 "8"|"11"|
  "17"|"21"|"25"，pascal 为 "fpc"，cpp 为 "11"|"14"|"17"|"20"|"23"。
  worker 按版本选择编译器/flags（javac -source/-target 或等价 JDK；fpc）。
- `language_options`（可选，≤256 字符）：题目钉死的编译附加参数（如 `-O2
  -march=native`）。worker 把它按空白切分后原样追加到编译命令的 argv 末尾
  （Java 路径忽略或映射到 javac 侧；Pascal 传给 fpc）。该字段服务端创建题目
  时已校验为 shell 安全字符集，worker 无需再过滤，但仍必须用固定 argv 数组，
  禁止拼接 shell 字符串。

## 编译/运行约束

- Java: 内存限制按 JVM 放宽（建议 memory_bytes × 4，栈不限），wall-clock
  与 CPU 限制照常；`-J-Xmx` 由 worker 传给 JVM。
- Pascal: fpc -O2。
- C++: 对应版本 std（-std=c++11/14/17/20/23），-O2。

## 结果

与 v3 结果契约完全一致：case 级 verdict/score、`peak_memory_kb`、
`compile_error` 时顶层带编译日志。比对失败 → wrong_answer，样例解释不影响评测。
