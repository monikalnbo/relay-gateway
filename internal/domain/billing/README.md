# domain/billing 计费规则

## 职责

- 干什么：usage 计价（向上取整到微元）、欠费判定、断连已交付内容结算规则、初始赠送 0.1 元规则。
- 不干什么：不写账本、不扣 Redis（application/settlement 编排）；不估算常规计费。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 计价函数 | [`internal/domain/billing/billing.go`](billing.go) | Rate/Usage/Cost()，整数运算 |
| 金额值对象 | [`internal/domain/money/money.go`](../money/money.go) | MicroYuan |

## 契约关系

- 谁调用我：application/settlement（算费）、application/gateway（预计花费）、application/recharge（赠送/抵扣）
- 我调用谁：domain/money
- 数据流向：上游 usage + 渠道费率 + 分组倍率 → 整数微元费用 → 结算落账

## 依赖方向

只依赖 domain/money。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：Cost() 纯函数已定义，断连估算规则待实现。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

禁止浮点算钱；估算只许断连兜底并标记；舍入规则变更须同步账单说明。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [A1 并发在途预估失真击穿欠费上限：预估计入输入规模，未传 max_tokens 按分组默认上限](../../../docs/vulnerability-checklist.md#a1)
- [A4 断连估算系数保守上限，防卡断连少付](../../../docs/vulnerability-checklist.md#a4)
