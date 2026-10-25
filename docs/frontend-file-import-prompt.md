# 前端更新提示词：文件外链导入（免费文件站转存）

后端新增 `POST /files/import`：用户先把文件上传到免费临时文件站（0x0.st、pixeldrain、file.io、s.ee、tmpfile.link），再把**链接**交给后端，服务端拉取并转存到自己的 bucket，返回与 `POST /files` 完全相同的文件记录。适合大文件、弱网上传场景（上传走第三方，不经本站上行带宽）。依据 `api/openapi.yaml`（`/files/import`）与 `docs/error-codes.md`（新增 import_* 错误码）。

## 1. API 约定

`POST /files/import`，JSON body：

```json
{
  "category": "testdata",          // 必填：testdata | assets（与 POST /files 一致）
  "problemSlug": "tc11223",        // category=testdata 时必填，需有该题管理权限
  "url": "https://0x0.st/abcXYZ",  // 必填：https 直链（见下方"支持的服务商"）
  "name": "data.zip",              // 可选：文件名提示，服务商不给文件名时用于内容类型嗅探
  "contentType": "application/zip" // 可选：覆盖嗅探结果
}
```

- 认证/验证码与 `POST /files` 完全一致：Bearer 必带；`testdata` 需 reCAPTCHA v3（action `file_write`，header `X-Recaptcha-Token`），`assets` 免验证码。
- 支持 `Idempotency-Key` 请求头（超时重试时复用同一 key，避免重复转存）。
- 成功 **201**，返回文件注册记录（`{fileId/id, category, contentType, checksum, size, createdAt, ...}`，与直传相同），后续 preview/testdata 药稿引用等流程不变。
- 导入是**同步**的：服务端要先把文件从第三方拉完（200 MiB 上限），大文件可能耗时数秒到数十秒。UI 需要 loading 态（转圈 + "正在从文件站下载…"），fetch 端超时给足（建议 ≥ 120s）。

## 2. 支持的服务商与链接形态

| 服务商 | 可接受的链接 | 说明 |
| --- | --- | --- |
| 0x0.st | `https://0x0.st/{key}` | 直链，直接粘贴 |
| pixeldrain | `https://pixeldrain.com/u/{id}`、`/l/{id}` | **分享页链接可直接粘贴**，后端自动解析为 `api/file/{id}` 直链 |
| file.io | `https://file.io/{key}` | 直链；**一次性下载**，导入成功后原链接即失效，前端不要对同一链接重试两次（改用 Idempotency-Key，失败后需用户重新上传） |
| s.ee | 直链 | 若粘贴的是网页页链接会得到 `import_html_page`（见下） |
| tmpfile.link | `https://tmpfile.link/...` 或其 CDN `d.tmpfile.link`、`d1-d10.tfdl.net`、`zip*.tempfilestorage.link` 直链 | 7 天过期 |

上传入口建议在文件上传组件加一个 Tab/按钮「从链接导入」，旁边放"先上传到 0x0.st / pixeldrain 等免费文件站，然后把链接粘贴到这里"的说明文字。

## 3. 错误处理（全部走标准错误信封，`code` 做本地化键）

下载环节的失败是本接口的主要错误来源，**必须按 code 区分文案**（完整表见 `docs/error-codes.md` 新增「外链导入」一节）：

| code | 建议文案 |
| --- | --- |
| `import_invalid_url`（400） | "仅支持受支持文件站的 https 直链"（details.reason=redirect 时：文件站跳转到了不支持的域名） |
| `import_html_page`（400） | "请粘贴文件的直接下载链接，而不是网页地址" |
| `import_not_found`（404） | "链接已失效，请重新上传并生成新链接" |
| `import_forbidden`（403） | "文件站拒绝了这个链接（可能需要权限或已被删除）" |
| `import_rate_limited`（429） | "文件站限流，请稍后重试" |
| `import_too_large`（413） | "文件超过 200 MB 导入上限"（details.limit 为字节数） |
| `import_unreachable`（502） | "无法连接到文件站，请检查链接或稍后重试" |
| `import_upstream_error`（502） | "文件站服务异常，请稍后重试" |

`details` 携带 `field=url`、`host`（上游域名）、`status`（上游状态码），可用于调试面板；普通用户只看本地化文案。

其余错误与 `POST /files` 一致：`unauthorized`、`forbidden`（非题目管理者）、`recaptcha_*`、`invalid_input`。

## 4. 交互细节

1. 粘贴链接后、提交前，前端可做一次本地预检：必须是 `https://`，host 等于白名单域名（0x0.st / pixeldrain.com / file.io / s.ee / tmpfile.link 及其子域，含 *.tfdl.net 与 *.tempfilestorage.link），否则直接提示，不发请求。
2. 成功后把返回的文件记录并入现有上传列表（与直传同样展示 checksum/size/contentType），testdata 流程继续走草稿工作区引用该 fileId。
3. 不要对同一 url 静默自动重试超过 1 次；对 file.io 这类一次性链接，重试必然得到 `import_not_found`，应提示用户重新生成链接。
4. 白名单由服务端维护（新增文件站是后端配置变更），前端预检列表只是 UX 优化，不要写死为唯一校验——以后端返回的 `import_invalid_url` 为准。
