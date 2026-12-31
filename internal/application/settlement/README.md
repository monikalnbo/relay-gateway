# application/settlement 结算用例

## 职责

- 干什么：PG 先落账（request_id 幂等）→Redis 扣实时余额；PG 失败进待结算队列并告警，积压超阈值暂停新计费调用。
- 不干什么：不算价（domain/billing）、不直接写 SQL（ports.LedgerRepository）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 用例骨架 | [`internal/application/settlement/settlement.go`](settlement.go) | Settler，ErrNotImplemented |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | ledger 不分区全局唯一 + settled_requests 幂等 |
| Lua | [`scripts/redis/deduct.lua`](../../../scripts/redis/deduct.lua) | 落账成功后扣实时余额 |

## 契约关系

- 谁调用我：application/gateway
- 我调用谁：domain/billing、domain/money、domain/requestid、ports
- 数据流向：usage 费用 → PG 流水 → Redis 余额/欠费状态 → 账单可查

## 依赖方向

依赖 domain + ports。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

顺序不可颠倒：先 PG 后 Redis；重复结算靠 request_id 幂等，禁止重复扣费。PG 写失败的待结算重试队列由 application/worker 消费，本模块只负责单次结算与入队。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [A2 PG 落账后 Redis 扣减失败须关准入窗口](../../../docs/vulnerability-checklist.md#a2)
- [A3 待结算队列挂 Docker 卷+fsync 不丢账](../../../docs/vulnerability-checklist.md#a3)
- [A4 断连估算标记与 usage 修正](../../../docs/vulnerability-checklist.md#a4)
