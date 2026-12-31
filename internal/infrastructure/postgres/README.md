# infrastructure/postgres PostgreSQL 实现

## 职责

- 干什么：最终账本仓储：客户/令牌/分组/渠道/流水/调用记录；参数化 SQL、短事务、固定加锁顺序、分区维护（DEFAULT+预建下 2 月）。
- 不干什么：不管实时余额准入（Redis）、不算价。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 实现骨架 | [`internal/infrastructure/postgres/postgres.go`](postgres.go) | Impl，ErrNotImplemented |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | 表结构唯一事实源 |
| 端口 | [`internal/application/ports/ports.go`](../../application/ports/ports.go) | LedgerRepository |

## 契约关系

- 谁调用我：application 经 ports.LedgerRepository 调用；cmd 组装
- 我调用谁：domain 值对象、PostgreSQL
- 数据流向：结算流水写入 → 账单查询；调用元数据按月分区落表

## 依赖方向

实现 ports；依赖 domain。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

禁止字符串拼接 SQL；排序/表名只许白名单；事务内不调上游。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
