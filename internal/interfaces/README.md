# interfaces 接口层

## 职责

- 干什么：对外面孔：协议 HTTP 入口、控制台 API、内嵌默认前端；默认拒绝鉴权、显式声明权限。
- 不干什么：不直接碰 infrastructure、不写领域规则。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 对外契约 | [`api/openapi.yaml`](../../api/openapi.yaml) | 全部 HTTP 接口唯一事实源 |

## 契约关系

- 谁调用我：下游客户 SDK、浏览器控制台、cmd 组装
- 我调用谁：application 用例
- 数据流向：HTTP 请求 → 用例 → 官方 error 信封/x-request-id 响应

## 依赖方向

依赖 application；不依赖 infrastructure。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：路由类型占位，未实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新路由必须显式声明权限并先改 OpenAPI；防越权/漏鉴权。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
