# application/ports 出站端口

## 职责

- 干什么：application 与外部世界的契约面：LedgerRepository、Admission、Upstream、IDGenerator 接口定义。
- 不干什么：不含任何实现；不 import infrastructure。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 接口定义 | [`internal/application/ports/ports.go`](ports.go) | 四个端口接口签名 |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | LedgerRepository 对应表结构 |
| Lua | [`scripts/redis/admission.lua`](../../../scripts/redis/admission.lua) | Admission 对应脚本契约 |

## 契约关系

- 谁调用我：application/gateway、settlement、recharge、admin（调用方）；infrastructure/postgres、redis、upstream（实现方）
- 我调用谁：domain 值对象
- 数据流向：用例 → ports 接口 → infrastructure 实现 → PG/Redis/上游

## 依赖方向

依赖 domain；infrastructure 实现本包接口。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：接口已定义，实现未做。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

改接口签名等于改契约，须同步全部实现与调用方；禁止在接口里漏出 SQL/Redis 细节。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
