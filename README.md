# relay-gateway

固定客户邀请制 AI Token 中转站（自研，DDD 骨架阶段，未实现业务）。

## 基线

- 客户来自软件定制业务的固定客群，邀请制/管理员建号；Token 为附带服务。
- Go 单服务 + Preact 轻量前端（框架接 HTML，外部 `web/` 覆盖热更新，改文字不重编后端）。
- 协议由用户按 URL 选择：`/anthropic/v1`、`/openai/v1`（chat/completions + responses）。
  Chat <-> Messages 双向转换；Responses v1 只同协议透传；无法转换的字段明确报错。
- 计费：初始赠送 0.1 元，余额 >= 0 可调用，一次可扣成负数，欠费止损；
  正式渠道必须返回 usage；已交付内容断连也计费，未输出不收费。
- 金额整数微元（1 元 = 1,000,000 微元），BIGINT/int64，禁止浮点。
- PostgreSQL 先落账（最终账本），Redis 管实时余额/并发/准入；账务零丢失优先。
- 调用记录按月分区 + DEFAULT 分区，只存元数据（花费/Token/IP/模型/状态），不存原文。
- 安全：参数化 SQL、默认拒绝鉴权、防越权/漏鉴权、管理员与客户接口分离、审计日志；
  允许并发，短事务、固定加锁顺序、`request_id` 幂等防死锁。
- Master Key 生产自动解锁（0400 密钥文件/secret 注入），管理员密码管敏感操作与轮换；
  上游密钥加密存储、内存解密，永不向下游显示上游身份。
- 错误按官方信封返回：余额不足 402，服务器繁忙分协议 529/429/503；
  `x-request-id` 为 4 组 4 位十六进制。
- 聚合支付与视频异步后置；v1 做文本/图片/渠道/令牌/分组/计费/日志。

## DDD 分层与依赖规则

依赖只向内：`interfaces -> application -> domain`；
`infrastructure` 实现 `application/ports` 接口；`cmd` 是唯一组装点。

| 层 | 目录 | 职责 |
|---|---|---|
| domain | `internal/domain/` | 纯逻辑零 IO：客户/令牌/分组/渠道/计费/协议聚合与值对象 |
| application | `internal/application/` | 用例编排：网关调用、结算、充值、管理；只依赖 ports 接口 |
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
