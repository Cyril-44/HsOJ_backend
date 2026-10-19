# 数据库架构

当前架构、数据流、MinIO UUID 存储、事务历史及回滚的 Mermaid 图统一维护在 [项目架构说明](../docs/architecture-overview.zh-CN.md)。

表结构以 [schema.sql](schema.sql) 为准；备份范围见 [数据库说明](README.md)。生产服务直接查询和更新实体、关系、版本表。历史与业务变化同事务提交，不保留旧 checkpoint 或启动业务缓存。
