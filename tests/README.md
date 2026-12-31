# tests 跨层契约/越权测试

## 职责

- 干什么：跨层端到端测试位——未登录访问、跨客户越权、普通客户打管理员接口、幂等结算（重复结算不重复扣费）、402/繁忙官方 error 信封契约、静态路由不吞 API 404/未授权。
- 不干什么：不放单元测试（单元测试跟模块走，放各包 `*_test.go`）；不测领域纯函数细节（那是 domain 包内测试）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 契约骨架 | [`tests/contract_test.go`](contract_test.go) | 占位用例，t.Skip 明示未实现 |
| 接口契约 | [`api/openapi.yaml`](../api/openapi.yaml) | 信封/状态码以此为准 |
| 模块契约 | [`internal/application/ports/README.md`](../internal/application/ports/README.md) | 幂等结算经 ports 验证 |

## 契约关系

- 谁调用我：CI 与开发者本地回归，一条命令跑全部：`go test ./...`（含本目录）
- 我调用谁：interfaces/httpapi、interfaces/console、application 用例（经公开入口，不绕鉴权直连内部）
- 数据流向：构造请求 → 全链路 → 断言状态码/信封/账目不变式

## 依赖方向

测试可依赖全部层公开入口；生产代码禁止依赖 tests。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点）。

## 状态

骨架：占位用例全部 `t.Skip` 并写明未实现原因，**不假绿**——跳过不等于通过，CI 报告里 Skip 必须可见，业务落地时逐个去掉 Skip 补真断言。

## 扩展方式与禁止事项

新跨层不变式（越权/幂等/信封）先在此登记用例再写实现；禁止把 Skip 改成空断言冒充通过；禁止在测试里放真实密钥/客户数据。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。

## 边缘漏洞清单用例

`contract_test.go` 含 [docs/vulnerability-checklist.md](../docs/vulnerability-checklist.md) 全部条目的占位用例（A1–D3，`t.Skip` 明示未实现）。优先落地四条：吊销 key 瞬间拒绝、伪造 XFF、跨客户账单/previous_response_id、上游错误体脱敏。
