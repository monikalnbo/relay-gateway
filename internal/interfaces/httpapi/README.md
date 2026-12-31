# interfaces/httpapi 协议 HTTP 入口

## 职责

- 干什么：/anthropic/v1、/openai/v1（chat/completions、responses）路由；官方 error 信封（402 余额不足、繁忙分协议）；x-request-id 响应头；embed 默认前端、外部 web/ 覆盖。
- 不干什么：不管计费/转换规则（application/domain）；不直连 PG/Redis。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 路由骨架 | [`internal/interfaces/httpapi/httpapi.go`](httpapi.go) | Route 类型，ErrNotImplemented |
| 内嵌前端 | [`internal/interfaces/httpapi/web_embed.go`](web_embed.go) | EmbeddedWeb embed.FS |
| 对外契约 | [`api/openapi.yaml`](../../../api/openapi.yaml) | 三协议入口定义 |
| 外部覆盖 | [`web/README.md`](../../../web/README.md) | web/ 优先于内嵌前端 |

## 契约关系

- 谁调用我：下游 SDK（Anthropic/OpenAI）、浏览器（默认前端）
- 我调用谁：application/gateway、domain/requestid、domain/protocol（入口识别）
- 数据流向：SDK 请求 → 鉴权/权限声明 → gateway 用例 → 流式响应或官方信封错误

## 依赖方向

依赖 application；不直接碰 infrastructure。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented，embed 占位页已就位。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

Anthropic 信封多加 code 字段须 SDK 实测；禁止 502 冒充余额不足。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
