# docs 设计文档

## 职责

- 干什么：UML 模块关系图等设计材料；不看图也能顺顶层 README 模块索引走文档。
- 不干什么：不是契约事实源，契约以 api/openapi.yaml、migrations、ports 为准。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| UML | [`docs/uml.svg`](uml.svg) | 模块关系图 |
| 边缘漏洞清单 | [`vulnerability-checklist.md`](vulnerability-checklist.md) | 四类漏洞逐条对策/归属/测试 |
| 模块索引 | [`README.md`](../README.md) | 顶层文档索引表 |

## 契约关系

- 谁调用我：人/Agent 阅读
- 我调用谁：无
- 数据流向：文档互链

## 依赖方向

零依赖。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：UML 已就位。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

图与代码不一致时以代码/契约文件为准并回头修图。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
