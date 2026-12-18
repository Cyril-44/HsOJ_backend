# 题目授权与整题版本

## 授权

题目主体是当前作者。作者、有效的平台管理员和已获全站题目管理权限的 Moderator 可以管理题目 ACL。其他用户通过题目 ACL 获得查看或编辑权限。只有 Site Owner 可以转移题目所有权。

ACL 主体为个人、真实域或域的指定角色集合。根域代表所有有效登录用户；普通域按当前成员、角色和黑名单动态匹配，不复制为个人授权。拒绝优先：拒绝查看同时禁止编辑，拒绝编辑保留查看能力，授予编辑包含查看。到期授权不参与计算。

列表范围为 `public`、`owned`、`shared`、`all`。管理员默认全部，其他用户默认公开；非管理员的全部仍执行权限检查。团队页的 `domainId` 筛选授权接收域，作者页通过 `ownerId` 筛选。管理员访问对象摘要是查询结果，不是额外的权限字段。

比赛临时访问只在指定比赛入口及有效赛时生效，明确拒绝仍然有效；不会进入普通题目列表，也不能用于普通提交或评测文件读取。

## 转移所有权

新站首次注册的账号是唯一的 Site Owner。其他管理员无法通过后台重置该账号的密码、停用该账号或改变其角色。站长身份不接受角色授权。旧站升级时先备份，在隔离库中核实站长账号 UUID 并验证迁移，再使用数据库所有者执行一次迁移。

```bash
psql -X -v ON_ERROR_STOP=1 -d hsoj -v site_owner_id="$SITE_OWNER_UUID" -f db/migrations/problem-ownership.sql
```

`PATCH /problems/{slug}/owner` 接收 `expectedProblemId`、`expectedOwnerId`、`expectedRevision`（当前 ACL 版本，初始可为 0）、`newOwnerId` 和 `reason`。站长账号须启用并具有管理员角色。新作者须是另一个已启用的账号。题号指向其他题目、作者变更或 ACL 版本冲突时返回 409。客户端刷新权限并再次确认后才能重试。

转移在同一事务中写入新作者和一条 ACL 修订，保留原规则及测试数据下载设置。修订记录原作者、新作者、操作人、时间和原因。题号、内容、文件、发布指针、提交及历史署名保持不变。原作者失去作者特权，独立授权继续生效。恢复 ACL 仅恢复规则和下载设置。要撤销转移，站长须发起另一次转移。

## 整题快照

题目 slug 通过 `PATCH /problems/{slug}/slug` 修改。请求必须带当前题目 ID、明确的链接失效确认和原因；占用、题目身份变化及活动翻译任务返回 409。旧 slug 不建立跳转或别名，旧链接会失效，且旧 slug 日后可能指向另一道题。归档响应包含系统生成的 `archivedSlug`，管理员按该 slug 恢复，原 slug 归档时立即释放。

这是后端部署变更。部署前先让旧版活动翻译任务排空；停止 API 后，以数据库 owner 身份各应用一次 `db/migrations/problem-file-history-identity.sql` 和 `db/migrations/translation-problem-tasks.sql`，再更新 API 二进制。

```mermaid
flowchart LR
  Web[Vue 编辑会话\n2 秒防抖与单一队列] --> Patch[PATCH editor\n版本检查与变化模块]
  Upload[流式上传与批量文件操作] --> DraftTx[同一 PostgreSQL 事务]
  Patch --> DraftTx
  DraftTx --> Revision[不可变整题修订]
  Revision --> Content[题面、配置、语言、标签组件]
  Revision --> Dataset[测试点、分数、依赖组件]
  Revision --> Manifest[整题文件清单]
  Manifest --> MinIO[MinIO 纯 UUID 对象]
  Revision --> Draft[当前草稿指针]
  Revision --> Sections[独立题面、配置、测试数据历史]
  ACL --> ACLHistory[独立 ACL 历史]
  Draft --> Publish[原子发布完整快照]
  Publish --> Published[当前发布指针]
  Published --> Submission[新提交与重测固定引用]
  ACL[独立版本的 ACL] --> Authorization[SQL 授权与分页]
  Members[当前成员与角色] --> Authorization
```

`problem.problems` 只存主体、题库及当前指针；修订通过外键引用不可变组件。未变组件复用引用。题面、配置、测试数据分别追加独立历史，仅真实变化时生成新版本；配置包含题库、语言、标签、难度及判题设置。测试数据历史保存完整用例与 UUID 文件清单引用，不保存文件字节增量。ACL 继续使用独立授权修订表，且只有管理权限可查看或恢复。

发布在同一事务原子固定当前题面、配置和测试数据草稿，旧提交继续引用原发布快照。恢复单个内容模块会保留其他模块当前值并追加草稿；ACL 恢复立即生效，不恢复题目内容。文件选择性恢复仍写入新的测试数据文件清单版本。

新提交、比赛提交和重测在同一只读数据库快照中读取发布配置及测试数据，避免恰逢发布时混用两个版本。只修改题面或配置时复用未变的测试点组件；从回收站恢复保留删除前的草稿及原发布指针，发布仍需明确执行。

`GET /problems/{slug}/editor` 不加载历史、测试点正文或提交统计。测试点通过 `/editor/testdata` 按需读取。PATCH 使用 `expectedRevisions` 按被修改模块检查版本，只返回确认版本，不回填表单。文件写入的 `If-Match` 使用测试数据模块版本，成功返回 `X-HsOJ-Revision`。发布先等待上传和保存完成，再提交指定草稿版本。冲突返回 409，保留本地输入。

模块历史通过 `GET /problems/{slug}/history/{section}` 分页读取，详情及恢复按模块版本 ID 定位。整题历史 `/history` 仍提供复合修订视图，同一批次操作 UUID 合并展示。ACL 也统一通过模块历史（`section=acl`）读取与恢复，ACL 变更立即生效，恢复追加新授权版本。

## 账户与域

除主页及登录、注册、刷新、必要能力初始化外，内容入口需要登录。个人资料对登录用户统一公开，仅支持邮箱登录。个人空间通过作者或所有者筛选，不再合成个人域。真实根域和团队域继续管理成员、角色、加入规则及其他业务权限。

注册开关与登录持久化天数保存在一个设置行，并使用版本比较与交换。关闭注册先于验证码及幂等响应处理；创建账户事务再次检查并与设置变更排序。已有账户登录与会话续期不受影响。

## 性能与验证

权限、范围、筛选、统计及分页在 SQL 中完成。列表只解码当前页摘要；正常编辑读取当前快照，历史按需读取。不使用业务缓存。每文件预览限制仍为 1 KiB。

`UNIFIED_MODEL_TEST_DATABASE_URL` 仅指向隔离库。`TestSQLWorkspaceDirectoryScale` 构造 6,000 道题、18,000 个修订、120,000 条 ACL 和 10,000 条成员关系，连续测量 30 次；设置 `UNIFIED_MODEL_BENCH=1` 检查列表与编辑快照 P95 不超过 100 ms。`UNIFIED_MODEL_QUERY_PLAN` 可指定私有查询计划输出文件。
