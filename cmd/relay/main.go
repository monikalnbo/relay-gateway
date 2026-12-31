package main

// 入口：只做组装（读配置 -> 建基础设施 -> 注入 application -> 起 HTTP），不写业务。
import "log"

func main() {
	// TODO: config.Load -> postgres/redis/upstream/crypto -> application -> interfaces/httpapi
	log.Println("relay-gateway skeleton: not implemented yet")
}
