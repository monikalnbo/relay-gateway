# application 应用层

## 职责

- 干什么：用例编排：网关调用、结算、充值、管理、后台任务（worker：待结算重试/按月建分区/探针熔断恢复）；只依赖 domain 与 ports 接口，不认具体数据库/Redis。
- 不干什么：不写 SQL、不发 HTTP、不写领域规则（规则回 domain）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 端口契约 | [`internal/application/ports/README.md`](ports/README.md) | ports 接口是本层与 infrastructure 的契约面 |

## 契约关系

- 谁调用我：interfaces/httpapi、interfaces/console
- 我调用谁：domain、application/ports
- 数据流向：接口层请求 → 用例编排 → ports 出站 → 结果/错误信封

## 依赖方向

依赖 domain + ports；被 interfaces 调用。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：用例结构体占位，ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新用例先定 ports 接口再写编排；禁止绕过 ports 直连 infrastructure。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
