# domain/group 分组聚合

## 职责

- 干什么：可用模型、上游渠道池、价格倍率、并发上限、欠费上限；令牌勾选分组决定能用什么。
- 不干什么：不管渠道健康探测、不管具体路由算法实现细节（在 application/gateway）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 聚合类型 | [`internal/domain/group/group.go`](group.go) | Group 结构 |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | groups + token_groups + group_channels 表 |

## 契约关系

- 谁调用我：application/gateway（选渠道池/倍率）、application/admin、domain/token
- 我调用谁：domain/channel（渠道池引用）
- 数据流向：令牌 → 分组 → 模型/渠道池/倍率 → 计价与路由

## 依赖方向

只依赖 domain 内值对象。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：类型已定义。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

倍率用整数千分比参与计价；禁止浮点倍率直接乘余额。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
