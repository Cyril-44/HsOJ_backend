# 外链导入前端契约

外链导入域名由服务端平台管理员维护，前端不得硬编码供应商或域名白名单。登录后可请求 `GET /files/import/domains` 获取当前允许的根域名（无 CAPTCHA，响应 `Cache-Control: no-store`）；根域名也匹配点分隔的子域名，空列表表示暂不可导入。该列表仅用于界面提示，服务端始终执行最终校验。

文件导入接口仍使用 `POST /files/import`，请求包含 `category`、`url`，可选 `problemSlug`、`name`、`contentType`，成功返回与直接上传相同的文件记录。认证、类别对应的验证码、幂等键、文件大小和上传进度行为沿用 OpenAPI 中各导入路由的约定。文件链接必须是 HTTPS；初始 URL、服务端重写地址及每次重定向均按本次抓取开始时读取的域名规则校验。导入可能同步耗时，界面应显示等待状态并允许足够长的请求时间。

平台管理员可通过 `GET/PUT /admin/file-import-domains` 查看和修改设置，并通过 `GET /admin/file-import-domains/revisions` 查看历史或通过 `POST /admin/file-import-domains/revisions/{revisionNo}/restore` 追加恢复版本。管理读取沿用 `/admin` 动态 `admin_read` 策略（action `read`）；变更和恢复都需要 reason、幂等键及动态策略下的 `file_import_domains_settings` 管理员 v3 验证。写入携带 `baseRevisionNo`；冲突时重新读取当前版本后由管理员决定如何提交。

错误码按 `docs/error-codes.md` 处理。代理地址和代理错误细节不得展示给浏览器或用户。
