# domain/money 金额值对象

## 职责

- 干什么：整数微元金额：1 元=1,000,000 微元，Add/Sub/Negative；全系统金额唯一表示。
- 不干什么：不做格式化展示（前端/接口层）、不做汇率。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 值对象 | [`internal/domain/money/money.go`](money.go) | MicroYuan int64 |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | 所有金额列 BIGINT 微元 |
| Lua 契约 | [`scripts/redis/deduct.lua`](../../../scripts/redis/deduct.lua) | 整数微元 DECRBY |

## 契约关系

- 谁调用我：domain/customer、domain/billing、application 全部账务用例、infrastructure/postgres、infrastructure/redis
- 我调用谁：无
- 数据流向：费用/余额以 MicroYuan 在各层间传递，落库 BIGINT、Redis 整数

## 依赖方向

零依赖纯逻辑。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：值对象已实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

禁止 float64 保存或扣减余额；显示层小数不参与账务。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
