# 数据库

PostgreSQL 是业务状态的唯一来源。账号、团队与权限、题目、内容、比赛、评测、翻译、文件登记和历史分别存表；没有内存业务缓存或 checkpoint 表。当前架构及 Mermaid 图见 [架构说明](../docs/architecture-overview.zh-CN.md)。

`schema.sql` 是当前开发阶段可直接重建的结构。当前格式与旧库不兼容，不提供迁移桥接。生产 API 要求 PostgreSQL 与 MinIO 可用；对象键必须是文件 UUID，分类和版本留在数据库。

API 使用专用登录角色 `hsoj_api`，不使用 PostgreSQL 超级用户，也不拥有数据库或业务表。管理员建表后，在 `hsoj` 数据库执行 `api-permissions.sql`：只授予 schema 使用、表查询/新增/修改及序列使用权限；没有物理删除、清空表、修改结构或禁用历史触发器的权限。重建数据库后需重新执行授权文件。其他数据库的 `PUBLIC CONNECT` 也必须收回，否则 PostgreSQL 会通过 PUBLIC 权限允许该角色连接；由管理员按集群中其他账号的需要分别授权。新建其他数据库后同样检查连接权限。

`backup_full.sh` 导出整库，并可镜像完整 MinIO 桶。`backup_problems.sh` 导出题目与其依赖：账号、域权限、文件登记与网盘、审计和翻译；不包含提交与社区当前表。为完整保存依赖对象，两者均镜像平铺 UUID 桶，不能再按 category 前缀导出。恢复到新建数据库，避免覆盖另一份操作历史。数据库备份与对象镜像期间应暂停写入，以获得一致的组合备份。

测试使用 `ci/postgres.sh` 创建独立数据库，不重建项目数据库。文件测试可连接实际 MinIO，也可通过 S3 HTTP fixture 使用真实 MinIO 客户端。
