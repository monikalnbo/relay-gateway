package worker

import (
	"context"
	"errors"
	"time"
)

var ErrNotImplemented = errors.New("worker: not implemented")

// Task 后台任务骨架：待结算重试、按月建分区、渠道探针/熔断恢复。
// 禁止把定时任务塞进 cmd/relay/main.go，调度/退避/停止条件都在本模块。
type Task interface {
	Name() string
	Run(ctx context.Context) error
}

// Worker 任务调度入口骨架。TODO: 按 README 编排 domain 与 ports。
type Worker struct {
	// Interval 调度间隔占位，真实值由配置注入。
	Interval time.Duration
}

func (w *Worker) Run(ctx context.Context) error { return ErrNotImplemented }
