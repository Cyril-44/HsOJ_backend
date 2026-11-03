# 一次性转换与切换

运行时代码只支持当前关系模型。旧实体 JSON 的解析仅位于 `cmd/rebuild-problem-model`；它不修改原数据库或 MinIO 对象，也不负责启动服务。

## 准备

在 PostgreSQL 管理员账户下创建一个空目标数据库，例如 `hsoj_next`。转换账户需要在目标库创建 schema、表、函数与触发器；应用账户仍使用 `hsoj_api`，不授予建表权限。

把连接信息写入自己管理的 0600 环境文件，内容为 `SOURCE_DATABASE_URL=...` 与 `TARGET_DATABASE_URL=...`。不要把该文件放进仓库。以下命令在 API 仓库执行：

```bash
cd /home/cyril/HsOJ/api
umask 077
set -a
source "$HOME/.config/hsoj/model-rebuild.env"
set +a
bundle="$HOME/.local/share/hsoj-maintenance/model-rebuild-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -m 700 -p "$bundle"
go build -o "$bundle/rebuild-problem-model" ./cmd/rebuild-problem-model
go build -o "$bundle/api.next" ./cmd/api
cp --reflink=auto bin/api "$bundle/api.before"
"$bundle/rebuild-problem-model" \
  --identity-archive db/backups/problems-20260927-230221 \
  --report "$bundle/preflight.json"
```

默认仅预检；报告文件必须是新路径。源、目标指向同一数据库或目标非空都会被拒绝。预检检查当前作者、修订、文件 UUID 和授权主体；无法确定的引用会阻止执行，不会自行猜测映射。请保留并解决报告中的问题后重新预检。旧 `unlisted/archived` 不生成根域授权。

`--identity-archive` 是可选的旧用户备份目录。工具验证 `SHA256SUMS` 中的用户数据和列定义，并仅用唯一、完全匹配的邮箱关联重建前后的操作人 UUID；不导入旧密码、角色或会话，映射记录在报告中，原始审计证据保留原 UUID。找不到唯一身份或文件 UUID 元数据时仍停止。缺少原文件的字节内容不能用空文件替代；应先从可靠备份恢复并验证。

此版本不会复制旧个人云盘节点、版本和历史。只要源库的 `storage.drive_nodes`、
`storage.file_versions` 或 `storage.node_history` 任一表有记录，预检就会停止，
并提示使用与旧源格式匹配的上一版整库转换工具准备数据库；不要绕过此检查或创建
同名空旧表。对已经处于旧关系模型的在线数据库，请先在停写维护窗口应用
[`db/migrations/file-manager.sql`](../db/migrations/file-manager.sql)，再按
[`migrate-drive-tree.md`](migrate-drive-tree.md) 转换个人云盘。该一次性工具保留源表为证据，
并在新快照全部写入后才允许运行新 API。

## 只转换指定题库

维护命令支持 `--bank main`，只转换该题库的题目及完整内容历史。省略该参数仍预检全库。
报告记录所选题库及未纳入新库的题目数量；原库及离线备份保持完整。
账号、会话、文件、提交和其他业务数据继续保留；如果这些记录引用未选择的题目，预检会停止，
避免生成悬空的提交、比赛或文件关联。该选项不允许忽略所选题目的缺失文件。

```bash
"$bundle/rebuild-problem-model" --bank main \
  --identity-archive db/backups/problems-20260927-230221 \
  --report "$bundle/main-preflight.json"
```

题号变更、从校验和验证过的副本恢复对象及补齐历史操作人，必须先在隔离的旧库副本中演练；
新旧题号映射、原文件元数据与恢复证据应单独保全。历史操作人无法关联当前账号时，
保留其原 UUID 为禁用的历史记录，不恢复旧密码、权限组或会话。不要向运行时代码加入旧格式解析。

## 停止写入、备份、转换

停止所有 API 实例及其他数据库写入任务。确认没有在途写入后，制作原库完整备份；保持该备份离线、私有、不可覆盖。MinIO 使用不可变 UUID 对象，本次不删除或改写桶。

```bash
systemctl --user stop hsoj-api.service
pg_dump --dbname="$SOURCE_DATABASE_URL" --format=custom --file="$bundle/source.dump"
sha256sum "$bundle/source.dump" > "$bundle/source.dump.sha256"
pg_restore --list "$bundle/source.dump" > "$bundle/source.dump.contents"
"$bundle/rebuild-problem-model" --apply \
  --identity-archive db/backups/problems-20260927-230221 \
  --report "$bundle/applied.json"
psql "$TARGET_DATABASE_URL" -X -v ON_ERROR_STOP=1 -f db/api-permissions.sql
```

转换在目标库的单个事务中完成，失败整体回滚。保留账户、密码哈希、会话、题目、提交、文件 UUID 和评测历史。旧独立题面与测试数据发布组合成当前整题发布快照，另保留当前草稿；历史数据和内部版本引用随之转换。原审计行原样保留为不可变证据，不能通过通用行回滚重新写入旧格式；应使用转换后的资源历史恢复。

## 切换与回滚

先把服务的 `DATABASE_URL` 改为目标库中 `hsoj_api` 的连接信息，并保留原配置副本。凭据继续放在服务的私有环境文件中。将已验证的前端构建产物与 API 同时切换，避免新旧契约混用。

```bash
install -m 750 "$bundle/api.next" /home/cyril/HsOJ/api/bin/api
systemctl --user restart hsoj-api.service
systemctl --user is-active hsoj-api.service
journalctl --user -u hsoj-api.service -n 50 --no-pager
```

检查登录及刷新、公开/协作/个人列表、编辑保存、历史、发布、提交与重测，再恢复写入。保留原数据库、旧二进制、旧前端产物和原配置，不要立即清理。

如果验收失败，先停止 API，恢复原连接配置、旧前端产物，然后执行：

```bash
systemctl --user stop hsoj-api.service
install -m 750 "$bundle/api.before" /home/cyril/HsOJ/api/bin/api
systemctl --user restart hsoj-api.service
```

切换后的新增写入不会自动逆向同步到旧库。因此应在恢复公开写入前完成验收；有新增写入后回滚必须先单独保全这些数据。
