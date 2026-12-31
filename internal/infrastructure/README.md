# infrastructure 基础设施层

## 职责

- 干什么：实现 ports：PostgreSQL、Redis、上游 HTTP、密钥加密、日志、配置。脏活都在这层。
- 不干什么：不写领域规则、不决定计费/准入策略（domain/application）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 端口契约 | [`internal/application/ports/ports.go`](../application/ports/ports.go) | 本层实现这些接口 |

## 契约关系

- 谁调用我：cmd/relay（组装注入）
- 我调用谁：domain、application/ports（实现接口）
- 数据流向：application 经 ports 调用 → 本层落 PG/Redis/上游

## 依赖方向

实现 ports，依赖 domain；不得被 application 直接 import。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：各 Impl 占位 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

换数据库/缓存只改本层；禁止把业务判断埋进 SQL/Lua。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
