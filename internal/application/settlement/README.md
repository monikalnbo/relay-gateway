# settlement

职责：结算用例：PG 先落账（request_id 幂等）->Redis 扣实时余额；失败进待结算队列。

依赖方向：依赖 domain + application/ports。

状态：骨架，未实现。接口已定义，实现时不得反向依赖外层。
