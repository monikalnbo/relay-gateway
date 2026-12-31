# infrastructure/redis Redis 实现

## 职责

- 干什么：实时余额/并发/欠费准入：执行 Lua 脚本原子判定，AOF 持久化，整数微元；PG 账本的实时投影。
- 不干什么：不是最终账本；不单独决定欠费规则（domain/customer）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 实现骨架 | [`internal/infrastructure/redis/redis.go`](redis.go) | Impl，ErrNotImplemented |
| Lua 契约 | [`scripts/redis/admission.lua`](../../../scripts/redis/admission.lua) | 准入：余额>=0 且并发未满 |
| Lua 契约 | [`scripts/redis/deduct.lua`](../../../scripts/redis/deduct.lua) | 结算后扣实时余额 |
| 端口 | [`internal/application/ports/ports.go`](../../application/ports/ports.go) | Admission |

## 契约关系

- 谁调用我：application 经 ports.Admission 调用；cmd 组装
- 我调用谁：domain/money、Redis
- 数据流向：准入检查 → 放行/402；结算后扣减 → 欠费标记

## 依赖方向

实现 ports；依赖 domain。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

禁止浮点进 Lua；Redis 宕机计费默认关闭，恢复后按 PG 重建。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
