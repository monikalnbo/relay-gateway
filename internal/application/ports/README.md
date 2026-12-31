# ports

职责：出站端口接口：仓储、Redis 准入、上游调用、密钥解密、时钟/随机。application 只依赖接口。

依赖方向：依赖 domain；infrastructure 实现本包接口。

状态：骨架，未实现。接口已定义，实现时不得反向依赖外层。
