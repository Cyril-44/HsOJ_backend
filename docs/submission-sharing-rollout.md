# 提交公开设置上线

普通提交使用独立的 `sharing`：公开记录只向当前有题目查看权限的用户开放；源码还需单独开启。
作者和平台管理员保留访问能力，题目编辑者保留原有结果查看能力，但不会因此取得私有源码。
临时提交和比赛提交保持私有。重测不会修改公开设置。

`PATCH /submissions/{id}/sharing` 使用 `expectedVersion` 防止覆盖并发修改；
`GET /submissions/{id}/sharing` 按需读取作者自己的历史。恢复追加修订，不删除历史。

## 首次上线

无需调整表结构。旧提交的转换只存在于单用途维护命令中，运行时不读取旧授权字段。
先构建并保留旧二进制、静态资源和数据库备份；先更新配套 Worker，再停止 API 写入并转换：

```bash
cd /home/cyril/HsOJ/api
go build -o /tmp/update-submission-sharing ./cmd/update-submission-sharing
/tmp/update-submission-sharing
systemctl --user stop hsoj-api.service
/tmp/update-submission-sharing --apply
# 安装已验证的新 API 二进制与前端静态资源后：
systemctl --user start hsoj-api.service
```

凭据沿用 API 配置及环境变量，不写入命令行。默认只统计，显式 `--apply` 才写入。
转换保留全部提交、源码、评测和文件引用；旧开源普通提交成为公开且开源，
其他记录保持私有。初始化写入审计历史，重复执行不再修改已初始化的记录。
在 API 停止期间执行，避免旧进程覆盖新字段。

## 验证与回退

启动后检查健康状态、封禁标签、作者开关和拥有题目查看权限的另一个用户的实际访问结果。
回退版本必须保留新的公开设置检查；用户修改设置后直接运行旧授权代码可能恢复过期的公开状态。
初始化失败时事务完整回滚，可在 API 仍停止时重试。原二进制与数据备份用于维护窗口中的受控回退。
