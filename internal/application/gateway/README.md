# application/gateway 网关调用用例

## 职责

- 干什么：一次调用全流程编排：鉴权→Redis 准入→选渠道→协议转换→上游流式转发→结算；首字节前可切渠道，已输出后断连按已交付结算。
- 不干什么：不写 HTTP 路由（interfaces/httpapi）、不写 SQL/Lua（infrastructure）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 用例骨架 | [`internal/application/gateway/gateway.go`](gateway.go) | Gateway 结构体，ErrNotImplemented |
| 端口 | [`internal/application/ports/ports.go`](../ports/ports.go) | Admission/Upstream/LedgerRepository |
| 对外契约 | [`api/openapi.yaml`](../../../api/openapi.yaml) | 三协议入口 |

## 契约关系

- 谁调用我：interfaces/httpapi
- 我调用谁：domain/customer、token、group、channel、protocol、billing、ports、application/settlement
- 数据流向：下游请求 → 准入 → 上游流式响应 → usage → 结算 → 响应/402/繁忙信封

## 依赖方向

依赖 domain + ports。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

切渠道只许首字节前；已交付不免费、未输出不收费；错误不降级掩盖。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
