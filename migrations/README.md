# migrations 数据库 DDL

## 职责

- 干什么：表结构唯一事实源：customers/groups/tokens/channels、ledger 不分区保 request_id 全局唯一、settled_requests 幂等、call_records 按月分区+DEFAULT。
- 不干什么：不写应用 SQL（infrastructure/postgres）、不存数据。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| DDL | [`migrations/0001_init.sql`](0001_init.sql) | 建表/索引/分区 |
| 仓储实现 | [`internal/infrastructure/postgres/README.md`](../internal/infrastructure/postgres/README.md) | 参数化 SQL 实现方 |

## 契约关系

- 谁调用我：infrastructure/postgres、部署初始化
- 我调用谁：PostgreSQL
- 数据流向：DDL → 建表 → 仓储读写；分区预建下 2 月

## 依赖方向

零依赖文档层。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：0001 草案。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

金额 BIGINT 微元；分区唯一约束须含分区键，流水表不分区。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
