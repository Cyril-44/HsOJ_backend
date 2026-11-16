# 前端文件模块接口说明

实现文件上传、题面资源渲染、个人网盘、题目测试数据和评测产物下载时，以 `api/openapi.yaml` 为最终 HTTP 契约。

## 分类与上传

文件 ID 由后端生成。MinIO 对象键等于 UUID，浏览器只调用 API，不访问 MinIO。

| 内容 | 上传接口 | 权限与 CAPTCHA |
| --- | --- | --- |
| 题面图片、附件（`assets`） | `POST /files`；JSON 只接受 `content` 或 `contentBase64` 之一 | 登录；免 CAPTCHA |
| 题目测试数据 | `POST /problems/{slug}/files`，或专用 multipart `/files/upload` | 题目编辑权限；v3 `problem_write` 或 `file_write` |
| 个人文件 | `POST /drives/me/entries` | 登录；v3 `file_write` |

测试数据仍属于题目的完整草稿/发布模型。编辑 case 时可用现有文本字段，服务端会将内容存为同题目文件；发布仍通过原有整题发布操作完成。

个人网盘上传必须带 `expectedRevision`。JSON 请求格式：

```json
{
  "expectedRevision": 4,
  "directory": "",
  "files": [{"name": "资料/说明.txt", "content": "文本", "contentType": "text/plain"}],
  "urls": [{"url": "https://configured-import-domain.example/file", "name": "资料/附件.pdf"}]
}
```

`files` 和 `urls` 可单独或同时提供。直接文件的 `name` 是相对路径；`content` 和 `contentBase64` 必须且只能提供一个。链接导入必须匹配服务端当前管理员维护的外链导入域名；前端不得硬编码域名列表，可请求 `GET /files/import/domains` 显示当前根域名（根域名也匹配点分隔子域名，空列表代表禁用）。每批最多 500 个文件、累计 200 MiB。JSON 请求体上限为 2 MiB；大文件批次改用 multipart，文件内容总量仍限 200 MiB，multipart 封装额外允许最多 4 MiB。

文件夹拖放使用 multipart：发送 `expectedRevision`，然后对每个文件按顺序发送一个 `relativePath` 文本字段和紧随其后的 `files` 文件字段。`relativePath` 可包含文件夹路径，`files` 的文件名应等于该路径的 basename。整批在一个快照事务中提交。

JSON 请求体通用限制为 2 MiB，base64 文本也计入。带 `Idempotency-Key` 时，限制内的请求还可获得响应重放；超大内容使用 multipart，不要扩大共享幂等缓存。所有写请求在冲突后应刷新当前 revision，再由用户明确重试。

## 个人网盘目录操作和历史

- `GET /drives/me` 返回当前 revision。
- `GET /drives/me/entries?path=&q=&page=1&pageSize=50` 返回当前目录的直接子项。目录有稳定 ID，空目录会保留。
- `POST /drives/me/operations` 批量执行 `mkdir`、`rename`、`move`、`copy`、`delete` 或 `extract`。请求必须包含 `expectedRevision`；覆盖路径必须显式传 `replace: true`。复制文件夹和压缩包解压由服务端递归执行。解压限制为最多 5,000 个条目、单文件 200 MiB、总解压 1 GiB；完整通过校验后才提交一次历史操作，空目录会保留。
- 剪切先更新当前会话的剪贴板；粘贴时才发送 `move` 请求，成功后清除剪贴板。复制/剪切粘贴作为单个原子操作提交，失败时保留原文件和剪贴板。
- `GET /drives/me/history` 分页浏览不可变整盘操作历史；`GET /drives/me/history/{operationId}?source=before|after` 浏览一次操作前后的快照。
- `POST /drives/me/history/{operationId}/restore` 以 `entryIds` 选择历史文件/文件夹并合并到最新状态。删除恢复要选 `source: "before"`；未冲突的当前内容会保留。碰撞需要显式覆盖。
- 不提供个人文件的逐文件版本页或回收站。删除会从当前树中移除条目，历史仍可选择性恢复。

多选使用 `POST /files/download-batch`，提交 `driveEntryIds`。文件夹由后端按当前所有者树递归展开并保留空目录；压缩包最多 5,000 个归档条目、500 个文件、总文件内容 200 MiB。整个请求只用一次 `file_download` CAPTCHA。其他来源可在 `entries` 中传 `{ "name": "空目录", "directory": true }`。

## 文件分享

`POST /drives/me/shares` 接受 `entryIds`、可选 `password` 和 `expiresAt`，把选定文件/文件夹当时包含的不可变对象固定到分享。密码必须为 8–72 UTF-8 字节；创建请求体上限 64 KiB，状态修改上限 4 KiB，匿名下载请求体上限 1 KiB。所有者通过 `GET /drives/me/shares` 分页管理分享，`PATCH /drives/me/shares/{shareId}` 用 `{ "revoked": true|false }` 撤销或重新启用。重新启用不会延长有效期，已过期的链接仍不可下载。

分享 URL 使用同源 `/file-shares/{capability}` 路径，不能带密码、MinIO 地址或令牌查询参数。未登录访问者先 `GET /file-shares/{capability}` 读取不泄露文件名的元数据，再 `POST /file-shares/{capability}/download` 发送可选密码下载。下载每次检查过期、撤销和密码；密码只放在 POST body。分享下载需要 v3 `file_download` CAPTCHA，不需要账户。

## 下载与安全

个人 userdata 的 `GET /files/{id}/raw` 和 `GET /files/{id}/download-url` 始终要求所属用户认证。管理员、队友或公开提交查看者不能代替所有者下载。下载 URL 是 API 路径，不是免鉴权签名 URL。`assets` 登录即可下载且免 CAPTCHA；题目测试数据沿用题目权限和专用预览接口。

使用 `fetch` 携带 `Authorization` 与所需 CAPTCHA 头，读取 Blob 后再用 `URL.createObjectURL` 显示或下载。不能把需要 Bearer 的 `/raw` 直接放入 `<img src>` 或新窗口。安全光栅图片可以内联显示；SVG、HTML 等主动内容按附件处理。资源替换、组件卸载和登出时调用 `URL.revokeObjectURL` 并清除内存中的用户文件。

区分 `401` 登录失效、`403` 权限或 CAPTCHA 失败、`404` 文件/分享不可用、`409 drive_revision_conflict` 当前树已变化、`409 path_exists` 目标冲突、`413 request_too_large` 请求超限和 `429 rate_limited` 分享密码尝试受限。只有 CAPTCHA 错误需要重新验证；权限错误不要循环弹验证。
