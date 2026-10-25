# 通信题的三种运行方式

| 模式 | 提交 | 每个测试点的执行 | 独立交互器文件名 |
| --- | --- | --- | --- |
| `dual_source` | A、B 两份完整程序 | 分别编译，A 退出后再启动 B | `interactor_dual_source.cpp` |
| `shared_source` | 一份完整程序 | 只编译一次，作为 A、B 依次启动两次 | `interactor_shared_source.cpp` |
| `single_source` | 一份完整程序 | 与普通交互题一样，仅启动一次 | `interactor_single_source.cpp` |

前两种模式的 **interactor 每个测试点只启动一次**，在 A、B 两次运行之间保持内存状态。
A 和 B 的选手进程、工作目录与管道独立，B 的时限从 B 实际启动时计算。
同一份源码执行两次也不会复用 A 的进程或临时文件。进程启动和退出由 Worker 负责，交互器负责分别给两组管道发送输入、读取输出和最终判定。

`single_source` 默认提交带 `main()` 的完整程序，不再要求 harness。
若作者需要函数题形式，可额外提供 harness 链接源码；链接后的程序同样只执行一次。

## 单个 interactor 的两组输入输出

前两种模式调用交互器时传入：

| 参数或流 | 内容 |
| --- | --- |
| `argv[1]` | 测试点输入文件 |
| `argv[2]` | 可写的交互器输出文件（testlib `tout`） |
| `argv[3]` | 标准答案文件 |
| `stdin` / `stdout` | 读取 A 输出 / 写入 A 输入 |
| `argv[4]` | B 输出的 FIFO 路径，交互器以只读方式打开 |
| `argv[5]` | B 输入的 FIFO 路径，交互器以只写方式打开 |

使用 `registerInteraction(4, argv)`，避免把 B 管道路径误当成 testlib 的额外选项。
A 可通过 `ouf` / `std::cout` 交互；B 可通过 `std::ifstream(argv[4])` / `std::ofstream(argv[5])` 交互。
每次发送后及时 flush。如果 A 需要读到 EOF 才退出，交互器完成 A 输入后应关闭自己的 stdout；如果 B 需要 EOF，则关闭对应的 `ofstream`。
交互器可以在等待 B 的期间保留 A 的计算结果，无需写入再读取中转文件，也不再接收“阶段编号”。

两个 B 管道只挂载给可信交互器，选手仍只访问自己的 stdin/stdout。
程序 A、B 各自在独立沙箱中运行，始终遵守全局执行槽与 CPU 分配。

`single_source` 使用普通 testlib 交互调用：`input output answer`，没有额外的 B 管道参数。

## 模式切换与文件管理

`typeConfig.interactor` 是当前启用的资产。
`typeConfig.communication.interactors` 按三种 mode 保留独立资产引用。
切换时保存当前引用并启用目标模式的文件，不覆盖其他模式的源文件；各模式的包装片段和可选 harness 同样保留。
只有当前启用的 interactor 会进入 Worker 任务。非编辑者读取题目时看不到这些私有源码或文件 UUID。

内联代码按对应模式的规范文件名上传；文件管理器右键还可以选择自定义文件作为当前模式的 interactor。
传统题与提交答案题可右键设置 checker；支持编译的题目可设置 header、前置与后置代码；通信题可设置可选 harness。
同名 header 替换引用，避免产生重复的 `#include` 文件名。
所有文件仍使用不可变 UUID 对象和整题文件历史；配置变更追加题目修订，恢复创建新修订。

## 耗时与评测记录

前两种模式分别返回 `stage_a_time_ms`、`stage_b_time_ms`；HTTP 测试点字段为 `stageATimeMs`、`stageBTimeMs`。
测试点 `time_ms` / `timeMs` 严格等于 A+B 的选手 CPU 耗时，可信交互器耗时不计入。
A+B 超过测试点 CPU 时限判 TLE；内存为 A/B 峰值的较大者。
实时完成通知、持久化评测记录、历史详情、最长单点耗时和提交总耗时使用同一口径。
普通单次交互和旧历史省略 A/B 字段，不伪造阶段耗时。

双进程通信题记录程序 A 输出、程序 B 输出、分段 stderr、交互器判定及原输入/答案引用。
A 输出是选手 A 实际写出的内容，不宣称它等同于交互器最终提供给 B 的输入。
单次模式使用普通交互题的双向记录和 `recordInteraction` 开关。
每份文件保留完整捕获内容，提供最多 1 KiB 预览；原测试数据权限保持不变。

示例代码及样例位于 `judger/examples/communication/`。API、前端和 Worker 必须同步更新；新的协议不会自动重测旧提交或改写历史记录。
