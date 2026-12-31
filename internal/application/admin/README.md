# application/admin 管理用例

## 职责

- 干什么：客户/令牌/分组/渠道管理；敏感操作（密钥导出/轮换/渠道修改）需管理员密码，全部写审计。
- 不干什么：不管客户自助功能（interfaces/console 客户面）、不直接碰密钥明文存储。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 用例骨架 | [`internal/application/admin/admin.go`](admin.go) | Admin，ErrNotImplemented |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | customers/tokens/groups/channels |

## 契约关系

- 谁调用我：interfaces/console（管理员面）
- 我调用谁：domain 全部聚合、ports、infrastructure/crypto（经 ports/注入）
- 数据流向：管理员操作 → 校验密码 → 改聚合 → 审计日志

## 依赖方向

依赖 domain + ports。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

管理员与客户接口分离；上游身份永不经此流向下游。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
