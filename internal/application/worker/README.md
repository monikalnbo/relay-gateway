# application/worker 后台任务

## 职责

- 干什么：所有后台/定时/重试任务的明确归属，v1 三件事都在这里编排：
  1. PG 写失败时的本地待结算重试队列（持久化队列消费、退避重试、积压超阈值告警并暂停新计费调用）；
  2. 按月自动建新分区（提前建好下 2 个月分区，DEFAULT 分区兜底，见 migrations）；
  3. 渠道探针/熔断恢复（被动健康信号优先，主动探针限次限费，熔断到期半开恢复）。
- 不干什么：不写领域规则（回 domain）、不直接写 SQL/发 HTTP（经 ports 出站）、不处理同步请求路径（那是 gateway/settlement）。

**禁止把定时任务、重试循环、探针协程塞进 `cmd/relay/main.go`**：main 只组装注入并启动 worker，任务的调度、退避、停止条件全部在本模块定义，免得入口变成垃圾场。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 任务骨架 | [`internal/application/worker/worker.go`](worker.go) | Worker/Task 接口，ErrNotImplemented |
| 端口契约 | [`internal/application/ports/README.md`](../ports/README.md) | 经 ports 访问 PG/Redis/上游，不直连 infrastructure |
| DDL | [`migrations/0001_init.sql`](../../../migrations/0001_init.sql) | 待结算队列、call_records 按月分区+DEFAULT |
| 结算规则 | [`internal/application/settlement/README.md`](../settlement/README.md) | PG 先落账失败才进待结算队列 |

## 契约关系

- 谁调用我：cmd/relay 启动时组装并拉起（只启动，不写任务逻辑）
- 我调用谁：domain（计费/渠道健康规则）、application/settlement（重试落账）、application/ports（仓储/探针出站）
- 数据流向：待结算队列/分区日历/渠道健康信号 → worker 调度 → ports 执行 → 审计/告警（observability）

## 依赖方向

依赖 domain + ports；被 cmd 组装启动。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：接口已定义，任务实现未做，未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新后台任务先在本模块登记（名称、触发方式、退避、停止条件、幂等键），再经 ports 出站；禁止在 main/interfaces 里私自起 goroutine 跑定时逻辑；重试必须幂等（request_id），禁止重复扣费；探针禁止烧钱（限次限费、429 退避）。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [A2 Redis 扣减重试/余额重建](../../../docs/vulnerability-checklist.md#a2)
- [A3 待结算队列回放](../../../docs/vulnerability-checklist.md#a3)
- [D1 按月分区提前建+DEFAULT 兜底](../../../docs/vulnerability-checklist.md#d1)
- [D3 429 不误熔断，探针限量恢复](../../../docs/vulnerability-checklist.md#d3)
