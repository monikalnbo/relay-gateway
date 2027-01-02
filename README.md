# relay-gateway

通用型 AI Token 聚合与分发中转站（对标 New API，支持客户自助注册多账户、统一接口协议转换、精细化令牌与渠道统筹治理，严格遵循 Go DDD 架构与微元整数账本）。

## 基线

- 面向公众与企业客户的通用型中转平台：支持客户自助注册多账户（邮箱校验/邀请返利 Aff/IP 限频与防薅赠金策略）、管理员统筹分组、卡密兑换码充值。
- Go 单服务 + 零依赖原生现代化前端（支持亮/暗色自适应与一键切换，外部 `web/` 覆盖热更新，改文案无需重编后端）。
- 通用协议入口：标准 `/v1/models`、`/v1/chat/completions`、`/v1/responses`、`/v1/messages`、`/v1/embeddings`、`/anthropic/v1/messages`、`/openai/v1/*` 及 Gemini 原生 `/v1beta/models/*`。
  Chat Completions <-> Anthropic Messages <-> Gemini GenerateContent 请求/响应/流式 SSE 全链路转换；Responses v1 同协议透传；无法转换的字段明确报错。
- 计费：注册体验金可后台热配且受每 IP 每日领奖次数防薅保护，余额 >= 0 可调用，单笔可扣成负数，欠费止损；
  支持单令牌独立额度上限、过期时间、模型白名单与 IP 白名单；渠道支持优先级、权重均衡与模型映射重定向；已交付内容断连按保守系数结算，未输出不收费。
- 金额整数微元（1 元 = 1,000,000 微元），BIGINT/int64，禁止浮点。
- PostgreSQL 先落账（最终账本），Redis 管实时余额/并发/租约自愈准入；账务零丢失优先。
- 调用记录按月分区 + DEFAULT 分区，只存元数据（花费/Token/IP/模型/状态），不存原文。
- 安全：参数化 SQL、默认拒绝鉴权、防越权/漏鉴权、管理员与客户接口分离、审计日志；
  允许并发，短事务、固定加锁顺序、`request_id` 幂等防死锁。
- Master Key 生产自动解锁（0400 密钥文件/secret 目录挂载支持在线双解原子轮换），管理员密码管敏感操作与轮换；
  上游密钥加密存储、内存解密，永不向下游显示上游身份。
- 错误按对应协议官方信封返回：余额不足 402，服务器繁忙分协议 529/429/503；
  `x-request-id` 为 4 组 4 位十六进制。

## DDD 分层与依赖规则

依赖只向内：`interfaces -> application -> domain`；
`infrastructure` 实现 `application/ports` 接口；`cmd` 是唯一组装点。

| 层 | 目录 | 职责 |
|---|---|---|
| domain | `internal/domain/` | 纯逻辑零 IO：客户/令牌/分组/渠道/计费/协议聚合与值对象 |
| application | `internal/application/` | 用例编排：网关调用、结算、充值、管理、后台任务 worker；只依赖 ports 接口 |
| infrastructure | `internal/infrastructure/` | PostgreSQL/Redis/上游 HTTP/密钥加密/日志/配置实现 |
| interfaces | `internal/interfaces/` | HTTP 路由、控制台 API、内嵌前端 |
| observability | `internal/observability/` | 健康检查、指标、审计 |
| shared | `internal/shared/` | 跨层小工具，不放业务规则 |

## 其他目录

- `migrations/` DDL 草案（ledger 不分区保 request_id 全局唯一；call_records 按月分区）
- `scripts/redis/` Redis Lua 准入/扣减脚本草案
- `api/openapi.yaml` 接口契约骨架
- `web/` 外部 HTML 覆盖目录
- `config.example.yaml` YAML 配置示例（密钥不进配置）

## 如何扩展

新功能先落 domain 规则，再加 application 用例与 ports 接口，
最后在 infrastructure/interfaces 实现；新路由必须显式声明权限；
改契约先改 `api/openapi.yaml` 再改代码。

状态：骨架。接口与目录已定，业务实现未开始。

## 模块文档索引（不看 UML 顺着这里走）

每个模块目录都有 README，统一写清：职责（干什么/不干什么）、对外契约文件、谁调用我/我调用谁/数据流向、依赖方向、状态、扩展与禁止事项。

| 模块 | 职责 | 契约 | 文档 |
|---|---|---|---|
| `cmd/relay` | 组装注入、启动服务 | config.example.yaml / docker-compose.yml | [README](cmd/relay/README.md) |
| `internal/domain` | 领域层总览（纯逻辑零 IO） | 子模块 README | [README](internal/domain/README.md) |
| `internal/domain/customer` | 客户聚合、CanCall 欠费判定 | customer.go / customers 表 | [README](internal/domain/customer/README.md) |
| `internal/domain/token` | 下游令牌、分组勾选、只存哈希 | token.go / tokens 表 | [README](internal/domain/token/README.md) |
| `internal/domain/group` | 分组：模型/渠道池/倍率/并发 | group.go / groups 表 | [README](internal/domain/group/README.md) |
| `internal/domain/channel` | 上游渠道聚合、身份保密 | channel.go / channels 表 | [README](internal/domain/channel/README.md) |
| `internal/domain/billing` | usage 计价、欠费与断连结算规则 | billing.go Cost() | [README](internal/domain/billing/README.md) |
| `internal/domain/protocol` | 三协议统一表示与转换边界 | protocol.go Converter / OpenAPI | [README](internal/domain/protocol/README.md) |
| `internal/domain/money` | 整数微元金额值对象 | money.go / BIGINT / Lua 整数 | [README](internal/domain/money/README.md) |
| `internal/domain/requestid` | 4组4位十六进制请求 ID | requestid.go / ledger 唯一键 | [README](internal/domain/requestid/README.md) |
| `internal/application` | 应用层总览（用例编排） | ports 接口 | [README](internal/application/README.md) |
| `internal/application/ports` | 出站端口契约面 | ports.go 四接口 | [README](internal/application/ports/README.md) |
| `internal/application/gateway` | 网关调用全流程编排 | ports / OpenAPI 三入口 | [README](internal/application/gateway/README.md) |
| `internal/application/settlement` | PG 先落账→Redis 扣减结算 | ledger/settled_requests / deduct.lua | [README](internal/application/settlement/README.md) |
| `internal/application/recharge` | 充值/赠送、欠费抵扣 | ledger 流水 | [README](internal/application/recharge/README.md) |
| `internal/application/admin` | 客户/令牌/分组/渠道管理 | DDL / 审计 | [README](internal/application/admin/README.md) |
| `internal/application/worker` | 后台任务：待结算重试/按月建分区/探针熔断恢复 | ports / migrations 分区 | [README](internal/application/worker/README.md) |
| `internal/infrastructure` | 基础设施层总览（实现 ports） | ports.go | [README](internal/infrastructure/README.md) |
| `internal/infrastructure/postgres` | PG 账本仓储、参数化 SQL、分区维护 | migrations/0001_init.sql | [README](internal/infrastructure/postgres/README.md) |
| `internal/infrastructure/redis` | Redis 准入/扣减、AOF | scripts/redis/*.lua | [README](internal/infrastructure/redis/README.md) |
| `internal/infrastructure/upstream` | 上游流式转发、切渠道、探针 | ports.Upstream | [README](internal/infrastructure/upstream/README.md) |
| `internal/infrastructure/crypto` | Master Key 自动解锁、密钥加密轮换 | 0400 密钥文件 / compose secret | [README](internal/infrastructure/crypto/README.md) |
| `internal/infrastructure/logging` | 统一 JSON 日志、轮转 | module/request_id 字段约定 | [README](internal/infrastructure/logging/README.md) |
| `internal/infrastructure/config` | YAML 配置加载校验 | config.example.yaml | [README](internal/infrastructure/config/README.md) |
| `internal/interfaces` | 接口层总览（默认拒绝鉴权） | api/openapi.yaml | [README](internal/interfaces/README.md) |
| `internal/interfaces/httpapi` | /anthropic/v1、/openai/v1 入口、官方信封 | OpenAPI / embed 前端 | [README](internal/interfaces/httpapi/README.md) |
| `internal/interfaces/console` | 控制台余额/账单/令牌 API | OpenAPI /console/* | [README](internal/interfaces/console/README.md) |
| `internal/observability` | 健康/指标/审计 | Health 类型 | [README](internal/observability/README.md) |
| `internal/shared` | 跨层错误类型与校验 | shared.go | [README](internal/shared/README.md) |
| `api` | OpenAPI 契约唯一事实源 | openapi.yaml | [README](api/README.md) |
| `migrations` | DDL：流水不分区、调用记录按月分区 | 0001_init.sql | [README](migrations/README.md) |
| `scripts/redis` | Lua 准入/扣减脚本契约 | admission.lua / deduct.lua | [README](scripts/redis/README.md) |
| `web` | 外部 HTML 覆盖前端 | web/README 覆盖规则 | [README](web/README.md) |
| `docs` | UML 与设计文档 | uml.svg | [README](docs/README.md) |
| `docs/vulnerability-checklist.md` | v1.0 边缘漏洞清单（账务/协议/安全/运维四类，逐条对策+归属+测试） | tests/ 占位用例 | [清单](docs/vulnerability-checklist.md) |
| `tests` | 跨层契约/越权/幂等测试位 | openapi.yaml / ports | [README](tests/README.md) |
## Docker 部署与一键安装

部署在 Docker 内存储：`docker-compose.yml` 拉起 Go 服务 + PostgreSQL + Redis，
数据卷持久化 PG 账本、Redis AOF、外部 `web/` HTML 目录；密钥走 0400 文件只读挂载，
服务 `restart: unless-stopped` 自动拉起，Master Key 启动自动解锁。

一键安装（交互选绑定本机 IP 与开放端口）：

```bash
./install.sh
```

脚本只做本地安装动作：生成 `secrets/master.key`（0400）、`.env`（0600，含数据库密码）、
`config.yaml`，然后 `docker compose up -d --build` 并做健康检查。
默认绑定 127.0.0.1 只本机访问；填本机 IP 才对外开放。`.env` 与 `secrets/` 已 gitignore，勿提交。
