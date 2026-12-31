# application/recharge 充值/赠送用例

## 职责

- 干什么：管理员充值与初始赠送 0.1 元：先写流水再原子加 Redis 余额，欠费先抵扣，恢复 >=0 才可继续调用。
- 不干什么：不管支付渠道回调（聚合支付后置）、不管前端展示。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 用例骨架 | [`internal/application/recharge/recharge.go`](recharge.go) | Recharger，ErrNotImplemented |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | ledger 充值/赠送流水 |

## 契约关系

- 谁调用我：interfaces/console（管理员充值）、application/admin
- 我调用谁：domain/customer、domain/money、ports
- 数据流向：充值金额 → PG 流水 → Redis 余额增加 → 欠费状态解除

## 依赖方向

依赖 domain + ports。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

赠送单独记流水；禁止只改 Redis 不落账。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
