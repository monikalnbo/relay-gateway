# scripts/redis Lua 脚本

## 职责

- 干什么：Redis 原子脚本契约：admission 准入（余额>=0+并发）、deduct 结算后扣实时余额；整数微元。
- 不干什么：不决定规则（domain）、不落账（PG 先行）。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 准入脚本 | [`scripts/redis/admission.lua`](admission.lua) | KEYS/ARGV/返回值约定在文件头 |
| 扣减脚本 | [`scripts/redis/deduct.lua`](deduct.lua) | PG 落账成功后调用 |
| 实现方 | [`internal/infrastructure/redis/README.md`](../../internal/infrastructure/redis/README.md) | 加载并执行脚本 |

## 契约关系

- 谁调用我：infrastructure/redis
- 我调用谁：Redis
- 数据流向：准入判定/余额扣减原子执行 → 放行/402/欠费标记

## 依赖方向

零依赖脚本层。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：脚本草案已就位。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

禁止浮点进 Lua；改 KEYS/ARGV 约定须同步 redis 实现与本文档。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
