# domain 领域层

## 职责

- 干什么：纯逻辑零 IO：客户/令牌/分组/渠道聚合、计费与协议规则、金额与请求 ID 值对象。
- 不干什么：不碰数据库、Redis、HTTP、文件；不 import application/infrastructure/interfaces。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 子模块文档 | [`internal/domain/billing/README.md`](billing/README.md) | 各聚合独立 README，见顶层索引 |

## 契约关系

- 谁调用我：application 用例、infrastructure 实现（只读规则）
- 我调用谁：无（零 IO）
- 数据流向：application 传值对象进来，domain 返回判定/计价结果

## 依赖方向

只依赖 domain 内部；依赖只向内，domain 是最内层。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：类型与少量纯函数已定义。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新规则先落这里再写用例；禁止浮点算钱、禁止静默丢协议字段。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
