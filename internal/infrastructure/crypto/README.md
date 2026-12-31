# infrastructure/crypto 密钥加密

## 职责

- 干什么：Master Key 生产自动解锁（0400 文件/secret 注入）、上游密钥加密存储、内存解密用完清零、轮换重加密。
- 不干什么：不管管理员登录、不把密钥写进日志/接口/前端。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 实现骨架 | [`internal/infrastructure/crypto/crypto.go`](crypto.go) | Impl，ErrNotImplemented |
| 部署契约 | [`docker-compose.yml`](../../../docker-compose.yml) | 密钥文件只读挂载 |
| 安装契约 | [`install.sh`](../../../install.sh) | 生成 master.key 0400 |

## 契约关系

- 谁调用我：cmd 组装注入；application/admin 敏感操作；infrastructure/upstream 取密钥
- 我调用谁：文件系统/secret、domain/channel（密文）
- 数据流向：启动自动解锁 → 调用时内存解密渠道密钥 → 用完清零

## 依赖方向

依赖 domain；被 cmd 注入。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：未实现 ErrNotImplemented。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

禁止密钥进 config.yaml/仓库/日志；轮换须写审计。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。

## 边缘漏洞清单（本模块相关）

- [C2 Master Key 轮换 key_version 双解](../../../docs/vulnerability-checklist.md#c2)
