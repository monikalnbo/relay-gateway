# infrastructure/config 配置加载

## 职责

- 干什么：YAML 配置加载与校验；密钥不进配置，连接串走环境变量；绑定 IP/端口由 install.sh 写入。
- 不干什么：不管业务开关的领域含义、不存密钥。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 实现骨架 | [`internal/infrastructure/config/config.go`](config.go) | Impl，ErrNotImplemented |
| 配置契约 | [`config.example.yaml`](../../../config.example.yaml) | 字段唯一事实源 |

## 契约关系

- 谁调用我：cmd/relay 启动时调用
- 我调用谁：YAML 文件、环境变量
- 数据流向：config.yaml+.env → 校验 → 注入各模块

## 依赖方向

零业务依赖。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新配置先改 config.example.yaml 再改代码；禁止默认值掩盖配置错误。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [C3 可信 CIDR 收窄、拒绝 0.0.0.0/0](../../../docs/vulnerability-checklist.md#c3)
- [C5 上游 Base URL 内网校验开关](../../../docs/vulnerability-checklist.md#c5)
- [D2 连接/空闲超时分开配置](../../../docs/vulnerability-checklist.md#d2)
