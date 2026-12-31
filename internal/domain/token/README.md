# domain/token 下游令牌聚合

## 职责

- 干什么：一人一 key、勾选分组、并发与欠费上限；只存哈希与前缀，明文只在创建时显示一次。
- 不干什么：不生成随机数（走 ports.IDGenerator/随机端口）、不做鉴权 HTTP 响应。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 聚合类型 | [`internal/domain/token/token.go`](token.go) | Token 结构 |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | tokens + token_groups 表，前缀索引 |

## 契约关系

- 谁调用我：application/gateway（鉴权后取令牌权限）、application/admin（建/吊销）、interfaces/console
- 我调用谁：domain/group（分组归属）
- 数据流向：请求带 key → 按前缀定位 → 比哈希 → 取分组权限 → 准入

## 依赖方向

只依赖 domain 内值对象。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：类型已定义，鉴权实现未做。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

吊销须毫秒级生效（缓存版本号）；禁止明文存 key。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
