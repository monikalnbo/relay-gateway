# web 外部 HTML 覆盖目录

## 职责

- 干什么：Preact 轻量前端接 HTML；部署目录存在本目录时优先于 Go 内嵌默认前端，改文字只改 HTML 刷新生效。
- 不干什么：不开网页上传入口；HTML 里不放任何密钥；控制台不加载 Three.js。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 覆盖说明 | [`web/README.md`](README.md) | 优先级与安全边界 |
| 内嵌默认 | [`internal/interfaces/httpapi/web_embed.go`](../internal/interfaces/httpapi/web_embed.go) | 无外部目录时兜底 |
| 控制台契约 | [`api/openapi.yaml`](../api/openapi.yaml) | /console/* 接口 |

## 契约关系

- 谁调用我：浏览器客户/管理员；interfaces/httpapi 静态托管
- 我调用谁：interfaces/console API
- 数据流向：HTML/静态资源 → 浏览器 → 控制台 API 查余额账单

## 依赖方向

零依赖静态层；经 httpapi 托管。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：占位页。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

只许管理员文件系统修改；静态资源压缩+长期缓存省带宽。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
