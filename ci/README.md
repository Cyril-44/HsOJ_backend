# 持续验证

`ci/postgres.py` 分别为集成测试组、`internal/judge` 和 `internal/api` 创建临时数据库，避免消费其他测试组的评测任务。后两个包以 `TestSQL` 开头的测试自动加入数据库回归。包内测试保留在源码旁，跨模块场景放入 `ci/integration/`。

Redis 流测试与聊天 ACL 测试依赖 Redis 8.0.5；本地运行 `ci/run.sh` 前请确保
`redis-server` 为该版本。GitHub Actions 从官方发布包构建并校验 SHA-256。

管理员密码修改回归覆盖普通用户与本人拒绝、密码长度、理由校验、旧密码失效、
刷新会话撤销及脱敏审计；隔离 PostgreSQL 验证跨实例密码和会话生效。
团队成员目录覆盖 SQL 搜索、角色筛选、分页总数、团队隔离和仅成员/平台管理员访问。

`TestSQLSocialModules` 在隔离 PostgreSQL 中覆盖 Pastebin 所有权、私有历史隔离、
乐观锁、无变更保存、恢复追加修订及数据库历史保护；团队申请的批准、拒绝一次、
重新申请、永久拉黑、邀请次数与撤回；聊天的离线历史、参与者隔离、并发消息顺序、
幂等重试及搜索。实时验证启动临时 Unix socket Redis，通过真实 HTTP SSE 接收通知，
并检查事务 outbox 排空；不连接线上 Redis。已接入 `ci/postgres.py`。

`TestSQLAuthAuditLogs` 覆盖登录成功/失败、注册、刷新及宽限重放、邮箱/密码变更、
可信代理 IP、审计分类筛选和管理员边界，并检查认证事件没有凭据；
`TestSQLAuthAuditFailuresRollbackIssuance` 注入审计写入失败，验证账号、会话及刷新
轮换一起回滚，HTTP 返回 503 且不下发 Cookie。两项都由 `ci/postgres.py` 在隔离库运行。

审计分组回归覆盖 `account_security` / `drive_operations` 与原 source/action 的
并集、actor/日期交集、literal `drive_` 前缀、题目 `file_*` 不误入网盘、分页、
管理员边界和恢复历史拒绝 groups。内存与 HTTP 用例随常规包测试；SQL 分组用例
需要 `LIVE_DATABASE_URL` 指向由 `db/schema.sql` 初始化的隔离库。IP 归属地回归
使用测试内生成的小型 XDB fixture，验证离线查询、私有地址、未知/畸形输入、
并发与关闭，不需要下载或提交正式数据库。

提交可见性回归覆盖公开记录但不开源、题目 View 拒绝、撤回、历史恢复、仅作者修改、
团队成员不会隐式读取私有记录，以及比赛/临时提交固定私有。隔离 PostgreSQL 验证
跨实例即时生效、并发版本冲突、重测保留设置和不可变审计；一次性初始化命令验证
默认只预检、保持原源码与私有规则、重复执行不追加历史。临时 Fork 的 S3 fixture
要求至少两个文件并行读取，并校验最多六个并发、UUID 独立和 1 KiB 预览。

登录持久化回归覆盖 production HTTP、直接 HTTPS 和代理终止 TLS、可信代理范围、
重复协议头、Cookie 属性、并发刷新、管理员持久化天数、退出与 PostgreSQL 跨实例会话。
安装相邻 `web/` 的依赖及 Playwright Chromium 后，在 API 目录运行：
`HSOJ_BROWSER_SESSIONS=1 go test -race ./internal/api -run '^TestProductionRefreshCookieInBrowser$' -count=1 -v`。
该检查启动独立真实 API fixture 和 Chromium，通过非 localhost 测试域名验证浏览器
实际接收 Cookie、短令牌过期后刷新、轮换、浏览器恢复与退出，不预置 Cookie，
不拦截鉴权响应，也不连接线上数据库。临时监听和浏览器会在退出时清理。

评测文件预览回归验证每文件独立 1 KiB、中文边界、空文件、题目权限、
提交/修订/测试点绑定及只读历史。S3 fixture 验证大文件只发范围请求；
PostgreSQL 回归验证重启和重测后仍能读取原修订的文件描述。

主页回归覆盖管理员权限、匿名主页读取、倒计时日期/名称/数量校验及显式清空。
独立 PostgreSQL 测试验证简介与事件跨实例可见、清空后可回滚、原操作历史保留。

`bash ci/run.sh` 运行业务回归、Go 竞态检查和真实 PostgreSQL 集成测试。
设置 `CI_POSTGRES_URL` 指向允许创建数据库的测试服务；测试创建唯一的
`hsoj_ci_*` 数据库，应用当前 schema，并在退出时清理。不会重建项目数据库。

`ci/integration` 验证数据库直接读写、多个服务实例可见性、并发版本号、
删除后的历史与恢复、日志完整性和数据库禁止改写历史的约束。
翻译回归覆盖四种题面模式、多样例、空值及换行保留、Markdown 代码块、
PDF 引用、翻译失败不覆盖已有题面，以及任务和题目历史；模型请求使用
本地 HTTP fixture，不调用真实模型。
文件测试默认使用 S3 HTTP fixture。设置 `LIVE_MINIO_ENDPOINT`、
`LIVE_MINIO_ACCESS`、`LIVE_MINIO_SECRET` 后使用真实 MinIO，测试桶独立创建。

文件删除与个人网盘回归分别检查：批量删除只验证一次验证码、权限与引用冲突时
整批保留、审计写入失败时事务整体回滚；网盘覆盖目录/文件操作、并发修订冲突、
整盘历史恢复、幂等键冲突和所有者隔离。

个人网盘 SQL 回归 `TestSQLDrive*` 与 `TestLiveStorageCategoriesAndRestart` 使用
`LIVE_DATABASE_URL` 指向隔离 PostgreSQL；文件测试另可设置 `LIVE_MINIO_ENDPOINT`、
`LIVE_MINIO_ACCESS`、`LIVE_MINIO_SECRET` 使用独立测试桶。目录列表、计数、搜索和
分页在 SQL 执行；受限 API 角色测试覆盖原子批操作、重启后历史、对象引用、分享
撤销/重新启用、密码限速和匿名下载。不要用线上数据库或对象桶运行这些测试。

网盘 JSON 上传受 2 MiB 请求体限制；大批次使用
multipart，文件内容累计上限 200 MiB。解压展开期间限制 5,000 个条目、单文件
200 MiB 和总解压 1 GiB，完整验证后才提交一次目录快照。公开分享下载也需
`file_download` CAPTCHA，不要求登录。

整题文件历史覆盖上传分块合并、目录批量移动、完整快照恢复、过期版本冲突、
历史对象继续可读、跨题目权限与并发追加。`cmd/migrate-api-organization` 在隔离库中验证
当前旧模型到 team/site schema 的转换及审计证据；`cmd/migrate-drive-tree` 单独覆盖
旧个人云盘快照转换、重放验证与保留源表证据。

保留权限、评测协议、评分、隔离和真实故障路径的回归；移除只打印结果的
弱测试，避免用“没有报错”代替对业务结果的断言。

实时评测验证逐点开始/完成、并行快照、重复与乱序去重、重测隔离、接收中断后重放、SSE 鉴权和刷新恢复。PostgreSQL 回归验证跨服务实例恢复进度、按题目权重计分，并保留每次进度写入的不可变历史。Redis 流测试启动独立临时实例。

队列回归验证一次发布所有 Subtask、整批发送前校验、outbox 按 64 份切批、失败后整批重试，以及重新打开服务后不重复发布已提交的批次。测试不依赖线上 Redis 或数据库。

提交答案回归验证精确文件名匹配、多文件一次提交、完整字节与 1 KiB 预览分离、源码可见权限，以及 PostgreSQL 重新打开后的对象引用、幂等提交和重测历史。所有数据库测试均使用独立临时数据库。
数据发布后新增答案文件名时，单份及整题重测仍排队，保留原始上传和旧评测；Worker 将缺失文件的点判为 WA，且能区分真正提交的空文件。新提交继续校验完整文件集。

题目发布回归验证题面、时空限制、评测配置与元数据编辑只追加草稿，读取和评测
继续使用已发布快照，显式发布后才启用新配置。数据库测试覆盖跨实例读取草稿、
发布语言列表快照与历史恢复；文件 UUID 引用保持不变。

测试数据回归覆盖通过发布指针读取完整快照（不依赖 UUID/SQL 行顺序）、
新提交和重测使用新分数、草稿不影响评测、历史分数摘要不含测试文件内容。
管理员批量重测覆盖权限、幂等重试、原记录保留和 outbox 同事务提交；
最长单点耗时从测试点记录计算，读取历史评测不会改写历史行。

验证策略与日志筛选回归覆盖：九类操作目录、禁用验证码后仍需身份认证、
启用时失败拒绝、管理员边界、陈旧修订冲突、初始策略与恢复历史不可改写、
跨实例即时读取、同名操作的分类隔离、操作人和日期区间组合，以及筛选不拆分整次回滚事务。

CAPTCHA hostname 回归验证 v2/v3 使用精确配置的浏览器域名，即使 API 请求 Host
是内部地址也可通过；本机 IP host、未配置域名、缺失/非法 Google hostname、伪造
Origin/X-Forwarded-Host、v3 action/score 与读取 proof 的传输 Host/IP 绑定均有覆盖。
域名通过 `recaptcha.allowed_hostnames` 或逗号分隔的
`RECAPTCHA_ALLOWED_HOSTNAMES` 设置；仅精确匹配，不支持通配符。改动配置后重启 API。
独立运行配置检查：`go test -race ./internal/platform/config -count=1`。CAPTCHA HTTP
回归运行：
`go test -race ./internal/api -run '^(TestRecaptchaVersionCredentialsAndProxy|TestRecaptchaFailsClosed|TestRecaptchaEmptyProxyConnectsDirectly|TestRecaptchaConfiguredExactHostnamesV2AndV3|TestRecaptchaWithoutAllowlistRequiresExactRequestHostname|TestRecaptchaPolicyAlignment|TestRecaptchaVerifyTransportRetry|TestReadProofReusesVerificationAndRejectsScopeChanges|TestReadProofBindsTransportHostWhenConfiguredGoogleHostDiffers|TestBatchDownloadOneVerificationAndAllOrNothingPermissions|TestFileDownloadAuthorizationAndCaptcha|TestImportVerifiesBeforeConsumingProviderLink)$' -count=1`。
所有 PostgreSQL 验证使用独立临时数据库。

题目目录回归验证直接查题库、标签计数、题目标题投影、发布与草稿隔离、
个人授权及拒绝、角色集合、实时成员变化、到期及撤销、团队边界与只读历史。
列表不加载整站题面正文、草稿、测试数据或修订历史。

比赛回归覆盖显式零值、ACM/CF 默认设置、管理者编辑与失败原子性、
真假罚时、编译/系统错误豁免、赛制决定榜单可见性及管理者实时榜单、赛内私有题授权、普通入口隔离，
以及 CSP 结果的详情/历史/实时投影与所有赛制的测试点文件访问限制。

题目读取回归以 6,000 道题、18,000 份修订验证真实 SQL 分页、题库隔离、
草稿/发布筛选、按需历史、编辑权限，以及无关行格式异常不会影响题型目录和当前编辑快照。
统计覆盖原评测、重测排队后的过期结果排除，以及持久化后的当前判定。
`go run ./cmd/update-read-indexes` 必须通过环境变量 `MAINTENANCE_DATABASE_URL` 指定目标库的表所有者维护账户，
不会回退使用 API 配置的受限账户。补齐索引后，安装脚本使用
`go run ./cmd/update-read-indexes --check` 读取 API 配置并只读检查索引是否有效，
无需表所有者权限，不清理或改写业务数据；API 账户保持原有权限。
`ci/integration/read_indexes_test.go` 覆盖缺失索引、重复补齐、无 DDL 权限的检查及业务历史不变。
测量条件与结果见 `docs/read-performance.md`。

`internal/judge/temporary_test.go` 与 `internal/api/temporary_submission_test.go` 验证单题多关键字
排序先于分页、未知/隐藏指标、完整配对上传、幂等、私有权限、1 KiB 预览和重测。
`ci/integration/temporary_test.go` 在隔离 PostgreSQL 验证当前修订 SQL 指标、分页排序、
临时数据无题目记录、服务重新初始化后的文件引用、幂等与不可变重测历史。

整题模型测试位于 `internal/problem/workspace*_test.go`，覆盖不可变作者、跨实例 ACL、
角色变化及到期、完整发布、草稿隔离、恢复、生命周期历史及并发发布时读取一致性。
内容单独发布会复用未变的测试点组件；回收站恢复保留草稿，不隐式发布。
注册测试覆盖关闭先于验证码和幂等、在途请求的事务排序、设置恢复与已有会话续期。
一次性转换测试同时验证缺失文件引用阻断写入、身份备份校验及个人简介合并追加历史。

`TestSQLProblemReadHTTPBudget` 是可选 HTTP 验收，使用相同隔离库中的规模 fixture，
验证真实鉴权及响应开销。运行方式和实测值见 `docs/read-performance.md`。

临时提交文件流程覆盖本地多选、允许域名的链接 ZIP、路径/重复名/格式拒绝、
传统与交互格式、可选 checker、缺失 interactor、跨用户文件引用及私有预览。
固定源码和数据 UUID 在 PostgreSQL 跨实例、幂等重试和重测后保持一致。
普通比较不再提供 token 选项；checker 资产存在时推导特殊比较。

复制回归覆盖自定义题号校验与重名拒绝、编辑授权、私有作者归属、单条来源历史、完整文件字节与独立 UUID、
整题组件一致性、临时提交仅复制数据和配置，以及普通提交拒绝复制。
`cmd/rename-problem` 在隔离 PostgreSQL 中验证预检无写入、旧评测/文件历史保持不变、
改号后列表与重测、文件编辑、带文件的整题复制、并发题号冲突与失败事务不暴露暂存文件。

比赛回归覆盖个人私有提交约束、本场提交记录过滤、CSP 编译完成即时通知、固定状态与更新时间、后续逐点/最终结果不再触发 SSE，以及赛后解封。PostgreSQL 验证编译检查点跨实例持久化、当前修订的比赛筛选聚合及每个分数对应的运行时间和提交引用。

临时源码回归覆盖编辑器文本与文件 UUID 的互斥选择、空值/1 MiB 限制、较大 JSON 源码、幂等冲突，以及 PostgreSQL 重启后的完整源码和重测。测试点预览通过单点 SQL 读取描述；S3 fixture 使用相互等待的输入/答案请求验证并发范围读取，继续覆盖权限、历史绑定及每文件 1 KiB 限制。

`TestSQLTeamContestSubmissionDoesNotBlockAPI` 使用隔离 PostgreSQL、真实 API、
本地验证码服务和受限连接池，验证团队比赛并发提交完成后，验证码策略和鉴权仍能响应。
写锁竞争通过非阻塞数据库锁与连接释放重试实现，不占满池等待；幂等请求重复进入返回 409。

比赛 ACL 与邀请回归覆盖全站公开/撤回、域角色变化、拒绝优先、邀请密码与限速、禁用立即撤权、比赛作者不可转移和独立授权恢复。四连接池下并发十二次团队比赛提交使用本地验证码 fixture，验证其余请求保持可用。迁移测试验证只读预检、全站/团队授权转换、旧参与身份清理、不改变无关覆盖规则、离线回滚及再次转换，旧格式仅出现在维护命令中。`ci/postgres.py` 只通过环境传递数据库凭据，不放进命令参数。

CSP 提交记录回归同时运行内存与独立 PostgreSQL：作者、平台管理员和比赛 ACL 编辑者可列出并打开全体选手的提交及历史评测；普通选手只能打开自己的源码和编译记录，赛中不泄漏测试点、分数或评测耗时。撤销编辑授权立即生效；列表省略编译日志后仍按持久化编译状态正确显示 CE。普通选手的事件流在编译后不随测试进展变化。
