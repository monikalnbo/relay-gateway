# domain/customer 客户聚合

## 职责

- 干什么：客户状态（正常/冻结/欠费）、余额、分组归属；CanCall() 判定余额>=0 且未冻结才可调用。
- 不干什么：不管登录密码校验、不管充值渠道、不直接查库。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 聚合类型 | [`internal/domain/customer/customer.go`](customer.go) | Customer/Status/CanCall() |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | customers 表，余额 BIGINT 微元 |
| 控制台契约 | [`api/openapi.yaml`](../../../api/openapi.yaml) | /console/balance、/console/bills |

## 契约关系

- 谁调用我：application/gateway（准入判定）、application/recharge、application/admin、interfaces/console（展示）
- 我调用谁：domain/money
- 数据流向：余额/状态从仓储读入 → CanCall 判定 → 网关放行或 402

## 依赖方向

只依赖 domain/money。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：类型与 CanCall 已定义，仓储未实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

状态机变更先改这里并补测试；余额只用整数微元。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
