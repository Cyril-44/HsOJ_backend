# 通用文件上传与导入限制

本文盘点 API 当前实际执行的通用文件上传、外链导入、文件树和附件限制，供前后端开发与部署排查使用。运行代码是行为依据；OpenAPI 用于核对路由与载荷形状，未声明的字节上限不代表没有服务端限制。**提交、判题答案、临时提交、竞赛批次等判题专用端点的逐路由清单见[判题上传限制](./judge-upload-limits.md)**。

## 服务端路由清单

除非特别说明，容量中的 MiB 是 1,048,576 字节。这里的“文件内容”不含 multipart 边界与字段封装。

通用文件上传允许零字节文件。上限是拒绝超过额度的边界，不是最小文件大小。

| 路由 | 传输与实际限制 | 说明 |
| --- | --- | --- |
| `POST /personal/files` | JSON，带 `Idempotency-Key` 时整个请求体最多 2 MiB。只接受 `category=assets`；`content` 或 `contentBase64` 必须且只能传一个。 | 这是 assets（题图、通用附件、PDF 等）的单文件 JSON 入口。JSON 编码、base64 膨胀和元数据都占用 2 MiB，因此带幂等键时可上传的原始文件小于 2 MiB。未带幂等键时，handler 没有独立的字节上限。 |
| `POST /personal/files/upload` | multipart 单文件。文件内容最多 200 MiB，请求体最多 204 MiB（200 MiB 内容 + 4 MiB 封装）。 | `category` 可为 `testdata`、`assets` 或 `userdata`。按类别校验权限。它不提供 500 个文件的批传语义。 |
| `POST /personal/files/import` | 带 `Idempotency-Key` 时 JSON 请求体最多 2 MiB；每次拉取一个文件，下载内容最多 200 MiB。 | URL 导入；不带幂等键时 handler 未设置独立 JSON body 上限。允许的站点和出站安全约束见下节。 |
| `POST /problems/{slug}/files` | multipart，1–500 个 `file` 部分。所有文件内容合计最多 200 MiB，请求体最多 204 MiB。 | 可用 `path` 字段设置后续文件的目录前缀。路径须安全且批内唯一。整个批次校验并作为一次题目文件操作提交。 |
| `POST /problems/{slug}/files/import` | 带 `Idempotency-Key` 时 JSON 请求体最多 2 MiB；一次导入一个 URL，文件最多 200 MiB。 | 内容进入题目文件树；不带幂等键时 handler 未设置独立 JSON body 上限。支持名称和目录字段。 |
| `POST /problems/{slug}/attachments`、`POST /contests/{contestId}/problems/{problemLabel}/attachments` | multipart 单文件。handler 内容/请求体最多 20 MiB。若带 `Idempotency-Key`，外层幂等中间件会先把完整请求体收紧至 2 MiB。 | 题面附件上传，文件字段名为 `file`。Contest 路由作用于关联题目的题面附件。Problem 路由没有 `uploadTimeout` 中间件，Contest 路由有。 |
| `POST /personal/drive/entries`（JSON） | 完整 JSON 请求体最多 2 MiB；文件与 URL 项合计最多 500；文件内容和所有下载内容合计最多 200 MiB。 | JSON 的 `contentBase64` 本身计入请求体，故大文件批次应使用 multipart。链接项也计入文件数和内容总额。 |
| `POST /personal/drive/entries`（multipart） | 最多 500 个 `files`。文件内容累计最多 200 MiB，完整请求体最多 204 MiB。 | 每个 `relativePath` 字段最多 4,096 字节且须紧邻对应 `files` 部分。字段封装也受整体请求体限制。 |
| `POST /personal/drive/operations`（`action=extract`） | 最多选择 500 个归档文件，输入内容累计最多 200 MiB。展开最多 5,000 个归档成员、每个普通文件最多 200 MiB、全部展开内容最多 1 GiB。 | 这是已有个人盘归档的解压操作，不是上传路由。多个选中归档共用同一展开预算。拒绝路径穿越，冲突需显式选择替换。 |
| `POST /problems/{slug}/files/{fileId}/extract` | 已上传归档的展开最多 5,000 个成员、单文件 200 MiB、展开总量 1 GiB。 | 已有题目文件归档的解压。处理完成后才提交文件快照。 |

个人盘树操作与文件导入的稳定业务限制也记录在[开发约束](./development-constraints.md)中。默认幂等中间件只在请求带 `Idempotency-Key` 时读取/缓存请求体，默认最多 2 MiB；这是带键请求的额外限制，不是全局 HTTP body 上限。题目文件批量 multipart 上传不经该中间件；Drive JSON/multipart 上传无论是否带键都由 handler 强制执行自己的限制。其他表中标明“带键”的 JSON 路由若不带键，handler 当前没有额外 body 字节上限；外部代理仍可能限制请求。

### 其他写入中的附件或资源

- `PATCH /problems/{slug}/editor` 等 JSON 编辑载荷走公共 JSON 解码；带 `Idempotency-Key` 时最多 2 MiB，不带键时此 handler 路径没有独立 body 字节上限。题面分支中的文字/Markdown 属于该载荷，不是文件上传。
- 题面附件可先经个人文件 assets 上传，再由题面引用；上述专用 `/attachments` multipart 路由仍是 20 MiB 单文件入口。
- 用户头像和队伍图标字段接受外部 HTTP(S) URL 或精确的 origin-relative `/files/{uuid}/raw` 引用。URL 字段最多 2,048 字节；引用必须是小写标准 UUID，且不能带 query 或 fragment。它们不上传图片字节，也没有独立的头像文件尺寸限制。实际文件若经 assets 接口上传，仍按该接口上限。注意这里的资产引用形式 `/files/{uuid}/raw` 与 API 原始字节路由 `GET /personal/files/{id}/raw` 不同。
- OpenAPI 中提到的 `/assets/{uuid}` 是资源引用形式，不是独立上传 API。上传走 `POST /personal/files`、`POST /personal/files/upload` 或前述题面附件路由。

## URL 导入策略与时限

通用外链入口包括 `POST /personal/files/import`、`POST /problems/{slug}/files/import`，以及 Drive JSON 的 `urls` 项。它们调用同一 URL fetcher：

- 目标必须为 HTTPS、端口 443（或省略），主机名须匹配管理员维护的导入域名根或其点分隔子域名。初始地址、Pixeldrain 地址改写和每个重定向均重新校验。当前实现最多允许 3 次重定向跳转（第 4 个请求是最后可接受的目标请求）。
- 运行时解析目标主机并拒绝解析失败、私有地址或公私混合答案；直接、HTTP(S) CONNECT 和 SOCKS5 连接使用已校验的公网 IP。SOCKS5H 由配置的代理解析目标名，操作方须确保代理拒绝私有目标。详情见[服务配置中的文件导入说明](./configuration.md#service-integrations)。
- 每次 URL 下载最多 200 MiB。上传/导入请求的 API 预算为 24 小时（代码中的 `uploadTimeout`），该时限涵盖请求接收、排队、外链下载和保存；URL 客户端也有同一 24 小时总超时。网络拨号/单次地址尝试另有 30 秒超时，它不是 30 秒的完整下载时限。
- 导入域名列表来自 PostgreSQL 管理设置，不是前端硬编码清单；登录客户端可读 `GET /personal/files/import/domains`，管理员通过 `/admin/file-import-domains` 管理。

`file_import.proxy` / `FILE_IMPORT_PROXY` 只影响外链下载；环境变量覆盖 YAML。清空值表示直接连接且不继承通用 `HTTP_PROXY` / `HTTPS_PROXY`。代理配置无效会阻止 API 启动，代理失败不会回退直连。不要把带凭证代理地址写进文档、日志或客户端请求。

## 请求体、时间与部署入口

- API 幂等中间件仅对带 `Idempotency-Key` 的请求执行默认 2 MiB 请求体上限；特定上传路由无论幂等键与否都显式限制 body。共享 JSON 解码器本身不截断 body，故未带键的普通 JSON 写路由不应被描述为具有 2 MiB 服务端上限。
- 安装了 `withUploadTimeout(uploadTimeout)` 的上传路由有最长 24 小时的处理上下文；题面 Problem 附件上传是一个没有该 middleware 的例外。因此该数值不是所有上传 API、更不是全部 API 的统一时限。外部反向代理、负载均衡器和浏览器还可施加更短的连接或请求超时。
- 仓库生产 Nginx 站点文件 `web/deploy/hsoj-production.nginx` 配置 `client_max_body_size 204m`、`client_body_timeout 120s`、`proxy_send_timeout 600s`。部分上传路径的读取响应超时设为 `86400s`。Nginx 入口可能在 API 收到请求前先返回 413，缓慢发送 body 也可能触发 120 秒 body 超时。反代配置是部署策略，不是 API 的 per-file 业务上限。运维若使用其他入口，应协调其 body size / timeout 设置与目标路由。仅放宽代理不会改变 API 限制。
- Nginx 的 `m` 单位与 API 使用的 MiB 均为 1,048,576 字节，因此 `204m` 与 API multipart 上限的名义总量一致；各层仍可能因请求封装、路由或外部代理配置而呈现不同的有效限制。

### 浏览器侧限制不是服务端契约

前端当前会把题目文件批次按 500 个文件和 200 MiB 内容上限切分，并以最多 3 个后台上传任务并发运行。这些是浏览器便利与队列策略。API 对题目文件批次本身也强制 500 个和 200 MiB 上限。文件类型提示、拖放和进度显示仍属于客户端行为，不会放宽或替代服务端校验。

## 代码与接口依据

路由映射见 [`internal/api/router.go`](../internal/api/router.go)；通用上传和 URL 导入限制见 [`file_handlers.go`](../internal/api/file_handlers.go)、[`file_import.go`](../internal/api/file_import.go)、[`drive_tree_handlers.go`](../internal/api/drive_tree_handlers.go)、[`drive_extract.go`](../internal/api/drive_extract.go)、[`file_extract.go`](../internal/api/file_extract.go)、[`problem_attachments.go`](../internal/api/problem_attachments.go) 与 [`idempotency.go`](../internal/api/idempotency.go)。契约路由位于 [`api/openapi.yaml`](../api/openapi.yaml)。运行限制变更时应同步更新本参考、OpenAPI 和相关前端/部署说明。
