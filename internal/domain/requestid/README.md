# domain/requestid 请求 ID 值对象

## 职责

- 干什么：4 组 4 位小写十六进制 ID，如 ab12-cd34-ef56-7890；格式校验 Valid()。
- 不干什么：不生成随机数（ports.IDGenerator）、不做幂等存储（settled_requests 表）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 值对象 | [`internal/domain/requestid/requestid.go`](requestid.go) | ID/Valid() 正则 |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | ledger/settled_requests 以 request_id 全局唯一 |

## 契约关系

- 谁调用我：interfaces/httpapi（x-request-id 响应头）、application/gateway、application/settlement（幂等键）、infrastructure/logging
- 我调用谁：无
- 数据流向：请求进入生成 ID → 贯穿日志/账单/错误响应 → 结算幂等键

## 依赖方向

零依赖纯逻辑。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：校验已实现，生成器未实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

密码学随机生成，撞唯一约束重新生成；格式变更须同步 DDL 与文档。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
