# infrastructure/logging 结构化日志

## 职责

- 干什么：统一 JSON 日志流：module/request_id/客户/令牌/渠道/模型/耗时/错误类型，按大小与天数轮转；可按模块过滤、按 request_id 追全链路。
- 不干什么：不是账本（PG 流水为准）；不记录提示词/回复原文与密钥。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 实现骨架 | [`internal/infrastructure/logging/logging.go`](logging.go) | Impl，ErrNotImplemented |

## 契约关系

- 谁调用我：全部层（横切）；cmd 组装
- 我调用谁：标准输出/日志文件
- 数据流向：各模块事件 → JSON 日志流 → 排障/审计

## 依赖方向

零业务依赖。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

错误须带模块与 request_id 定位；禁止用日志代替落账。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
