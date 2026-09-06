# API 与 Judge Worker 通信

## Redis streams

```bash
redis-cli XGROUP CREATE oj:judge:jobs judge-workers '$' MKSTREAM
redis-cli XGROUP CREATE oj:judge:results backend-results '$' MKSTREAM
```

API 写入 `oj:judge:jobs`，Worker 组 `judge-workers` 消费；Worker 将结果写入
`oj:judge:results`。Worker 只有在结果消息成功写入后才 ACK 任务。消息包含
`schema_version`、`message_type` 和 JSON `payload`，任务幂等键为
`job_id + attempt`。

源码、输入、期望输出和 checker 使用 `{uuid, download_url, sha256, size_bytes}`。
URL 必须是短期 HTTP(S) 预签名地址，不得包含用户名、密码或长期 MinIO 密钥。

Worker 只连接 Redis、MinIO 和 isolate，不连接 PostgreSQL，也不调用业务 API。
编译器、用户程序、checker 和 interactor 均必须经 isolate；网络默认关闭，并
限制 CPU、墙钟时间、内存、输出、stderr 和进程数。每个测试点应使用独立 box、
临时目录和 CPU。交互题及顺序敏感题应将 `max_parallel_cases` 设为 1。

运行参数通过 `JUDGE_JOBS_STREAM`、`JUDGE_RESULTS_STREAM`、`JUDGE_GROUP`、
`JUDGE_CONSUMER` 和 `JUDGE_RECLAIM_AFTER` 配置。
