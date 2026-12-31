# shared 跨层小工具

## 职责

- 干什么：错误类型（如 ErrInsufficientBalance）、通用校验；全层可依赖的最小公共面。
- 不干什么：禁止放业务规则，业务规则回 domain；禁止长成杂物间。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 公共定义 | [`internal/shared/shared.go`](shared.go) | ErrInsufficientBalance 等 |

## 契约关系

- 谁调用我：全部层
- 我调用谁：无
- 数据流向：错误值跨层传递，接口层映射为官方信封

## 依赖方向

零依赖。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：错误类型已定义。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新错误先想是否属 domain；能放 domain 的不放这里。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
