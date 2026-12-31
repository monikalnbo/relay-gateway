# observability 可观测

## 职责

- 干什么：每模块健康检查、指标、审计日志面；未就绪/locked 状态明确返回，不假装健康。
- 不干什么：不管业务规则、不代替账本与日志。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 健康类型 | [`internal/observability/observability.go`](observability.go) | Health 结构 |

## 契约关系

- 谁调用我：cmd 组装、install.sh 健康检查、运维探针
- 我调用谁：application/ports 只读面、infrastructure/logging
- 数据流向：各模块状态 → health 汇总 → 部署/告警判定

## 依赖方向

依赖 ports 只读面。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：类型已定义，采集未实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

健康检查失败须说清哪个模块；禁止 ||true 式降级掩盖。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
