# FujiPic 开发指南

FujiPic 是一个 Go 单二进制图床。SQLite 保存元数据、配额预留和后台任务；原图及预览存放在私有对象存储中。HTML、CSS 和 JavaScript 嵌入二进制，前端没有构建步骤。

## 从哪里改

| 改动 | 入口与约定 |
|---|---|
| 网页和 API | 路由与处理器在 `internal/server/`，模板及静态资源在 `web/`。界面文案支持简体中文、正體中文和 English；翻译错误消息时保持 API 错误码稳定。 |
| 账号与凭据 | 区分浏览器会话与有权限范围的 API Token。设置页新建 Token 默认 90 天，显式输入 `-1` 表示永久；API 省略有效期或传 `0` 时沿用 `TOKEN_TTL`。 |
| 数据与存储 | 查询放在 `internal/store/`； schema 变更新增 `migrations/NNNN_*.sql`。通过 `internal/bucket/` 解析图片所属桶，用 `storage.Store` 访问对象；自定义桶凭据加密保存。 |
| 上传与预览 | `internal/upload/` 和 `internal/media/` 负责校验、入队和记录状态。保留原图；扩展格式的内容验证和预览解码由无网络的 `converter/` 经 Unix socket 完成。不要在 Go Web 进程加载这些解码器或执行上传的 SVG。格式限制见 [媒体说明](docs/MEDIA.md)。 |
| 图片分发与删除 | 公开 `/i/` 成功响应不设 Cookie：CDN 可缓存一年，浏览器每次复用前须重新验证；错误响应 `no-store`。删除时在同一事务为原图、预览及各图片域名记录刷新任务，由后台重试。部署规则见 [部署指南](docs/DEPLOYMENT.md)。 |

## 如何验证

从仓库根目录运行，Go 版本以 `go.mod` 为准。行为变更要有回归测试；HTTP 和存储逻辑可用 `httptest`、临时 SQLite 和内存存储验证，不需要云凭据。

```bash
gofmt -l cmd internal migrations web   # 应无输出
go build ./...
go vet ./...
go test ./...
go test -race ./...
```

按改动范围补充检查：

```bash
node --check web/static/app.js
node --test scripts/test-app-js.mjs
python3 -B scripts/test-browser.py      # 需要 Chrome/Chromium，可设置 CHROME_BIN
PYTHONPATH=converter python3 -B -m unittest -v test_server
bash -n scripts/verify-cdn.sh          # 只检查语法，不验证边缘缓存
```

原生解码测试在隔离转换器镜像内运行，具体命令见 [CI](.github/workflows/ci.yml)。本地 UI 开发可用 `STORAGE_DRIVER=memory`，重启后对象会丢失。不要提交 `.env`、数据库、备份或真实凭据。CLI 备份通过 `DATABASE_PATH` 指定源数据库，通过 `fujipic backup -out <目标路径>` 指定输出。
