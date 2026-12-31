# domain/protocol 协议模型

## 职责

- 干什么：Anthropic Messages / OpenAI Chat / Responses 统一内部表示与转换边界：Chat<->Messages 双向，Responses v1 只同协议透传。
- 不干什么：不做 HTTP 收发、不管上游连接；不做模型推理/工具编排。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 转换接口 | [`internal/domain/protocol/protocol.go`](protocol.go) | Kind/Converter 接口 |
| 对外契约 | [`api/openapi.yaml`](../../../api/openapi.yaml) | /anthropic/v1/messages、/openai/v1/chat/completions、/openai/v1/responses |

## 契约关系

- 谁调用我：application/gateway（转发前转换）、interfaces/httpapi（入口协议识别）
- 我调用谁：无 IO，只依赖 domain 值对象
- 数据流向：下游协议请求 → 内部表示 → 上游协议请求；响应反向转换流式增量

## 依赖方向

零 IO，只依赖 domain 内值对象。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：接口已定义，转换实现未做。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

无法可靠转换的字段明确报错，禁止静默丢弃；新协议先扩 Converter 与 OpenAPI。

**IO 边界硬规则**：本模块只做纯结构体/事件切片的映射函数（输入结构体/字节切片 → 输出结构体/字节切片），禁止 `http.ResponseWriter`、`bufio.Reader`、`io.Reader/Writer` 等 IO 类型进入 domain，禁止在本模块读流、刷写、起协程。SSE 的读流在 `infrastructure/upstream`，刷写在 `interfaces/httpapi`，两者把切好的事件片交给本模块映射。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [B1 previous_response_id 校验 customer_id+group_id 防串号](../../../docs/vulnerability-checklist.md#b1)
- [B2 首字节事件分类：排除 keep-alive/message_start/空 chunk，含工具调用 delta](../../../docs/vulnerability-checklist.md#b2)
