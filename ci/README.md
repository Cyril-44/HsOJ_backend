# 持续验证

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

保留权限、评测协议、评分、隔离和真实故障路径的回归；移除只打印结果的
弱测试，避免用“没有报错”代替对业务结果的断言。
