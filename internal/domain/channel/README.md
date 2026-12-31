# domain/channel 上游渠道聚合

## 职责

- 干什么：上游协议、模型、费率、健康状态；上游身份/地址/密钥永不向下游暴露。
- 不干什么：不发 HTTP 请求（infrastructure/upstream）、不解密密钥（infrastructure/crypto）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 聚合类型 | [`internal/domain/channel/channel.go`](channel.go) | Channel/Protocol |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | channels + group_channels 表，密钥密文列 |

## 契约关系

- 谁调用我：application/gateway（选渠道）、application/admin（渠道管理，敏感操作需管理员密码）
- 我调用谁：domain/protocol（协议种类）、domain/billing（费率）
- 数据流向：分组渠道池 → 选健康渠道 → upstream 转发 → usage 回结算

## 依赖方向

只依赖 domain 内值对象。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：类型已定义，健康状态机未实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

正式计费渠道必须返回 usage，否则不得进正式分组。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
