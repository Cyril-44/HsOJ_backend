# 前端文件模块更新提示词

请根据当前后端的 `api/openapi.yaml` 更新文件上传、题面资源渲染、网盘下载、测试数据管理和评测产物下载。保留现有 UI 风格，并完成以下接口迁移。

## 分类与上传

文件 ID 为后端生成的 UUID，MinIO 对象路径不作为浏览器下载地址：

| 分类 | 对象路径 | 上传入口 | 上传 CAPTCHA |
| --- | --- | --- | --- |
| 测试数据 | `testdata/<uuid>` | `POST /files`，`category: "testdata"`，必须带 `problemSlug`，需要题目管理权限 | v3 `file_write` |
| 题面图片、附件 | `assets/<uuid>` | `POST /files`，`category: "assets"` | 不需要 |
| 用户文件 | `userdata/<uuid>` | `POST /drives/me/nodes`；带 `nodeId` 时创建新版本 | v3 `file_write` |

所有上传都必须带 `Authorization: Bearer <accessToken>`。`content`（文本）与 `contentBase64`（二进制，标准 base64，不含 data URL 前缀）必须且只能提供一个；可以指定 `contentType`。网盘新文件还需要 `name`。不要传入 ownerId、对象路径或自行选择文件 UUID。使用 `Idempotency-Key` 重试写请求时保持相同请求体；目前带该请求头的 JSON 总体积上限为 2 MiB，base64 的体积也计算在内。暂不支持分片上传。

`POST /files` 返回标准 JSON envelope，文件信息在 `data` 中：`id/category/ownerId/problemSlug/objectKey/contentType/checksum/size/createdAt`。网盘接口继续返回 `DriveNode`，使用它的 `fileId` 下载，`id` 用于节点和版本操作。

测试点编辑仍可提交 `input: {text: "..."}` / `expectedOutput: {text: "..."}`，后端会转存为测试数据对象，响应只返回 `{fileId}`。也可提交已经上传的 `{fileId}`，但必须是同一题目的 testdata，不能同时传 text 和 fileId。新内容对应新 UUID，不覆盖旧版本。

## 下载、图片与附件

所有文件，包括 assets，都要求已登录。浏览器不要直接访问 MinIO，不要在 URL 查询参数中携带 accessToken 或 CAPTCHA token。

可以直接调用 `GET /files/{id}/raw` 下载，或者先调用 `GET /files/{id}/download-url` 获取路径。后者返回：

```json
{
  "data": {
    "fileId": "<uuid>",
    "category": "userdata",
    "url": "/files/<uuid>/raw",
    "expiresIn": 0
  }
}
```

`expiresIn: 0` 表示稳定的后端路径，不是免鉴权的签名 URL。返回中不再有 `preview` 或 MinIO 地址。`GET /drives/me/files/{fileId}/download-url` 保留为 userdata 专用兼容入口，响应格式相同。

权限规则：

- `userdata`：当前用户必须是所属用户；管理员、队友以及公开提交的查看者也不能代替所属用户下载。历史版本沿用原用户归属。
- `testdata`：下载策略必须显式开启，并且当前用户能查看关联题目。默认禁止下载，上传者也不例外。不能通过题目是否公开自行推断可下载。
- `assets`：登录即可下载，免 CAPTCHA。

userdata 和 testdata 的 **download-url 与 raw 两个请求都需要 v3 action `file_download`**，头为 `X-Recaptcha-Token`。若分两步请求，必须分别生成新 token，不能复用；直接请求 raw 可减少一次验证。上传、网盘删除和版本恢复使用 `file_write`。

使用 `fetch` 携带 Authorization 和所需 CAPTCHA 头，成功后读取 Blob，再使用 `URL.createObjectURL` 显示图片或触发下载；下载文件名使用网盘节点 name 或前端已有附件名。不能直接将需要 Bearer 的 `/raw` 放进 `<img src>` 或新窗口链接。图片 Blob URL 在组件卸载、资源替换和退出登录时调用 `URL.revokeObjectURL`。不要把下载内容放进跨用户持久缓存；退出登录时清空内存资源。

仅安全的光栅图片可内联渲染；SVG/HTML 等主动内容按附件处理，不插入页面 DOM。

## 测试数据下载策略

在具备题目管理权限的界面增加“允许下载”开关和历史记录：

- `GET /files/{id}/download-policy`：使用 v3 action `file_read`；返回 `data: {fileId, allowed, revisions}`，revisions 按从旧到新排序。无历史时 allowed=false。
- `PATCH /files/{id}/download-policy`：使用 v3 action `file_write`，请求 `{allowed: true或false, reason: "非空原因"}`；reason 最多 2048 字符，返回新策略版本。
- 每个版本包含 `revisionNo/allowed/changedBy/reason/createdAt`。恢复旧设置时，用该版本的 allowed 值发起新的 PATCH 并填写恢复原因；不要修改旧历史。
- 禁止下载不会阻止后端评测机读取测试数据。撤回后，新的下载请求立即重新检查权限。

评测结果中的 input/answer 不再提供正文 preview，只保留文件引用、大小和 truncated。界面显示“下载测试数据”操作，不要把缺失 preview 当作空文件或请求失败；文件是否能下载以后端响应为准。输出和日志的完整文件属于 userdata，按所属用户规则处理。

## 错误与验收

处理 `401` 登录失效、`403` 权限或 CAPTCHA 失败、`404` 文件不存在或已删除、`503` CAPTCHA 服务不可用。不要遇到错误后尝试直连 MinIO或匿名下载。只有 CAPTCHA 类错误才重新验证；权限不足不应循环弹验证。

验收至少覆盖：未登录无法访问任意分类；已登录可加载 assets 且不触发 CAPTCHA；userdata 跨用户下载失败；testdata 默认拒绝、开启后可下载、撤回后拒绝；历史 userdata 版本下载；二进制图片上传与显示；下载请求使用正确 action 与独立 token；退出登录清理已加载资源。
