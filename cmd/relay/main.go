package main

// 入口：只做组装（读配置 -> 建基础设施 -> 注入 application -> 起 HTTP），不写业务。
import "log"

func main() {
	// TODO: config.Load -> postgres/redis/upstream/crypto -> application（含 worker 后台任务）-> interfaces/httpapi
	// 禁止在此写定时任务/重试循环，后台任务归 internal/application/worker。
	log.Println("relay-gateway skeleton: not implemented yet")
}
