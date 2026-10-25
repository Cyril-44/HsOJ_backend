# 整题文件历史

测试数据文件管理器以整道题的文件列表为版本单位。文件 UUID 和 MinIO
对象永不改变；上传替换、移动、删除和恢复只改变当前文件列表。
测试点、已发布数据及历史提交仍引用原 UUID，不因文件退出当前列表而失效。

`storage.problem_file_revisions` 保存操作、操作者、原因、变更和版本号；
`storage.problem_file_entries` 保存该版本的完整路径与对象引用。
文件写入、版本和审计同事务提交。上传和解压先准备全部对象，失败不发布半批文件。
目录移动使用一次批量请求；路径冲突或引用校验失败时整批保留。

超过 500 个文件或 200 MiB 的上传仍按请求分块，同一次选择及其重试共享
`operationId`。历史接口按操作合并分块，不按文件拆行。列表分页不包含文件内容；
展开操作后获取变更及完整文件列表。恢复整个列表时必须提交 `expectedRevision`，
版本变化返回 409，刷新后再确认。恢复追加新版本，不连带恢复测试点配置。

## 现有数据库的一次性更新

运行时只查询新表，没有旧格式读取、自动修复或回退逻辑。
旧格式转换仅存在于 `cmd/update-problem-file-history`。
原有 `storage.file_history` 审计行保持不可变，但业务历史不再读取它们。
旧批量删除保留原操作编号、操作者和原因；其余旧记录缺少可靠的操作边界，
相邻两秒内记录合并为明确标注的“导入文件历史”。原始行完整保存在数据库和私有备份中。

在 `api/` 中执行，维护账户通过环境注入，勿把连接串写入命令参数或日志：

```bash
go build -o bin/update-problem-file-history ./cmd/update-problem-file-history
go build -o bin/api.next ./cmd/api
set -a
source /home/cyril/.config/hsoj/database-admin.env
set +a
export DATABASE_URL="$DATABASE_ADMIN_URL"
unset DATABASE_ADMIN_URL

# 只验证；备份路径每次必须是新文件。
bin/update-problem-file-history -backup /private/path/file-history-check.json

systemctl --user stop hsoj-api.service
bin/update-problem-file-history -apply -app-role hsoj_api \
  -backup /private/path/file-history-before.json
mv bin/api.next bin/api
systemctl --user start hsoj-api.service
unset DATABASE_URL
```

实际切换前另保留数据库备份、旧二进制与前端资源，并同时更新前后端。
更新命令持有写锁、事务内应用当前 schema，校验所有历史快照后提交。
备份以 0600 创建并在提交前同步到磁盘；已转换的数据库拒绝重复运行。
不删除、改写或重传 MinIO 对象。
