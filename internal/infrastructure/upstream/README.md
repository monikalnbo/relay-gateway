# infrastructure/upstream 上游 HTTP 客户端

## 职责

- 干什么：流式转发、首字节前切渠道、客户断连取消上游、健康探针（被动优先，主动探针限次限费）。
- 不干什么：不管协议转换规则（domain/protocol）、不管计费。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 实现骨架 | [`internal/infrastructure/upstream/upstream.go`](upstream.go) | Impl，ErrNotImplemented |
| 端口 | [`internal/application/ports/ports.go`](../../application/ports/ports.go) | Upstream |
| 密钥来源 | [`internal/infrastructure/crypto/README.md`](../crypto/README.md) | 内存解密后注入请求头 |

## 契约关系

- 谁调用我：application/gateway 经 ports.Upstream 调用
- 我调用谁：domain/channel、domain/protocol、上游 API
- 数据流向：转换后请求 → 上游流式响应 → 增量回传 + usage 收集

## 依赖方向

实现 ports；依赖 domain。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

已输出后禁止静默拼接另一渠道内容；探针不能烧钱，429 退避。SSE 读流在本模块：把上游流切成事件片交 domain/protocol 纯映射，IO 类型禁止进入 domain；刷写在 interfaces/httpapi。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [B2 读流首字节判定执行](../../../docs/vulnerability-checklist.md#b2)
- [B3 上游错误归类、原文不透传](../../../docs/vulnerability-checklist.md#b3)
- [C5 Base URL SSRF/DNS 重绑定防护](../../../docs/vulnerability-checklist.md#c5)
- [D2 连接超时与流式空闲超时分开](../../../docs/vulnerability-checklist.md#d2)
- [D3 429 退避不熔断](../../../docs/vulnerability-checklist.md#d3)
