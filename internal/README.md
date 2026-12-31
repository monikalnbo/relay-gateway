# internal 内部包

## 职责
- 干什么：DDD 四层加横切模块的容器：domain / application / infrastructure / interfaces / observability / shared。
- 不干什么：本目录不放代码，只做分层导航。

## 契约关系
- 谁调用我：[cmd/relay](../cmd/relay/README.md) 组装注入。
- 我调用谁：层间依赖只向内，见各层 README：[domain](domain/README.md)、[application](application/README.md)、[infrastructure](infrastructure/README.md)、[interfaces](interfaces/README.md)。
- 数据流向：interfaces → application → domain；infrastructure 实现 application/ports。

## 依赖方向
依赖只向内，禁止反向依赖外层；infrastructure 不得被 application 直接 import。

## 状态
骨架。未实现处以 `ErrNotImplemented` 明示。

## 扩展方式与禁止事项
新模块先定层再建目录并写 README（职责/契约/关系/依赖/状态/扩展）。通用红线：参数化 SQL、整数微元、协议字段不静默丢弃、密钥不进仓库/日志/前端、错误不降级掩盖。
