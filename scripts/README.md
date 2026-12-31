# scripts 脚本

## 职责
- 干什么：运行时脚本契约，目前只有 [redis/](redis/README.md) Lua 准入/扣减脚本。
- 不干什么：不放业务规则（domain）、不落账（PostgreSQL 先行）。

## 契约关系
- 谁调用我：[infrastructure/redis](../internal/infrastructure/redis/README.md) 加载执行。
- 我调用谁：Redis。
- 数据流向：准入判定/余额扣减原子执行，整数微元。

## 依赖方向
零依赖脚本层；改脚本 KEYS/ARGV 约定须同步实现与文档。

## 状态
骨架：Lua 草案已就位。

## 扩展方式与禁止事项
禁止浮点进 Lua；新脚本建子目录并写 README。
