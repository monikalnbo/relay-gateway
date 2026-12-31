# cmd/relay 服务入口

## 职责

- 干什么：组装各层依赖、加载配置、启动 HTTP 服务；唯一允许 import 所有层的地方。
- 不干什么：不写业务规则、不写计费/协议逻辑；业务进 domain/application。

## 对外契约

| 契约 | 文件 | 说明 |
|---|---|---|
| 组装点 | [`cmd/relay/main.go`](main.go) | main() 注入 ports 实现到 application 用例 |
| 配置契约 | [`config.example.yaml`](../../config.example.yaml) | YAML 结构，密钥不进配置 |
| 部署契约 | [`docker-compose.yml`](../../docker-compose.yml) | 容器、数据卷、自动拉起 |

## 契约关系

- 谁调用我：进程启动（Docker/install.sh 拉起）
- 我调用谁：interfaces/httpapi、interfaces/console、infrastructure 全部实现、application 用例
- 数据流向：配置+密钥文件 → 组装 → 对外监听端口

## 依赖方向

依赖全部层；任何层不得依赖 cmd。依赖只向内（interfaces → application → domain，infrastructure 实现 ports，cmd 唯一组装点），禁止反向依赖外层。

## 状态

骨架：main 占位，未真正组装启动。骨架阶段接口与目录已定，业务实现由维护者逐步完善；未实现处以 `ErrNotImplemented` 明示，不假装可用。

## 扩展方式与禁止事项

新模块在此注册注入；禁止把业务判断写进 main；**禁止把定时任务/重试循环/探针协程塞进 main.go**，后台任务归 application/worker，main 只组装并启动它。

通用红线：禁止字符串拼接 SQL（参数化）、禁止浮点算钱（整数微元）、禁止静默丢弃协议字段（明确报错）、禁止密钥进仓库/日志/前端、禁止用 `||true`/catch 降级掩盖错误。改契约先改契约文件（`api/openapi.yaml` / `migrations/` / `ports`）再改实现。
