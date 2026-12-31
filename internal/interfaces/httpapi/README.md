# httpapi

职责：HTTP 路由：/anthropic/v1、/openai/v1（chat/completions、responses）；默认拒绝、显式声明权限；官方 error 信封；x-request-id 响应头。

依赖方向：依赖 application；不直接碰 infrastructure。

状态：骨架，未实现。接口已定义，实现时不得反向依赖外层。
