# interfaces/console 控制台 API

## 职责

- 干什么：余额（Redis 实时）、账单（PG 明细）、令牌与分组管理；客户/管理员接口分离，强制归属校验防越权。
- 不干什么：不管协议转发（httpapi）、不展示上游身份。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| API 骨架 | [`internal/interfaces/console/console.go`](console.go) | ErrNotImplemented |
| 对外契约 | [`api/openapi.yaml`](../../../api/openapi.yaml) | /console/balance、/console/bills |

## 契约关系

- 谁调用我：浏览器控制台（Preact+HTML）、管理员
- 我调用谁：application/recharge、application/admin、ports 只读面
- 数据流向：登录态 → 归属校验 → 余额/账单/令牌数据

## 依赖方向

依赖 application。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

客户 ID 从登录态取，不信前端传参；跨客户访问 CI 必测。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [C1 吊销 key/冻结同步失效 Redis 缓存零窗口](../../../docs/vulnerability-checklist.md#c1)
- [B1 跨客户查账单拒绝且不泄露存在性](../../../docs/vulnerability-checklist.md#b1)
