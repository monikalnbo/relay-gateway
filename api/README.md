# api 接口契约

## 职责

- 干什么：OpenAPI 契约唯一事实源：三协议入口、控制台余额/账单、402 官方 error 信封。改接口先改这里再改代码。
- 不干什么：不是实现；不写业务逻辑。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 契约文件 | [`api/openapi.yaml`](openapi.yaml) | 路径/方法/错误结构 |

## 契约关系

- 谁调用我：interfaces/httpapi、interfaces/console（实现方）；下游 SDK/前端（消费方）
- 我调用谁：无
- 数据流向：契约 → 前后端类型与校验 → 契约测试防漂移

## 依赖方向

零依赖文档层。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：主要路径已定义，字段待细化。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

破坏性变更须 CI 检查；Anthropic 信封字段以 SDK 实测为准。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
