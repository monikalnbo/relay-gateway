package worker

import (
	"context"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/application/settlement"
	"github.com/monikalnbo/relay-gateway/internal/observability"
)

// Task 后台任务接口：待结算重试、按月建分区、渠道探针/熔断恢复。
// 禁止把定时任务塞进 cmd/relay/main.go，调度/退避/停止条件都在本模块。
type Task interface {
	Name() string
	Run(ctx context.Context) error
}

// Worker 统一后台任务调度器。
type Worker struct {
	Interval time.Duration
	Tasks    []Task
	Logger   ports.Logger
}

// Run 启动时立即执行一轮任务，再按周期运行。
func (w *Worker) Run(ctx context.Context) error {
	w.RunOnce(ctx)
	return w.RunLoop(ctx)
}

// RunLoop 按周期执行所有后台任务直到 ctx 取消。
func (w *Worker) RunLoop(ctx context.Context) error {
	interval := w.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			w.RunOnce(ctx)
		}
	}
}

// RunOnce 顺序执行一轮所有注册任务（A3/D1 启动前同步回放与建分区）。
func (w *Worker) RunOnce(ctx context.Context) {
	for _, t := range w.Tasks {
		if err := t.Run(ctx); err != nil && w.Logger != nil {
			w.Logger.Warn("worker", "", "background task failed", map[string]any{
				"task":  t.Name(),
				"error": err.Error(),
			})
		}
	}
}

// ---------------------------------------------------------------------------
// Task 1: A2/A3 待结算队列回放
// ---------------------------------------------------------------------------

type PendingSettlementTask struct {
	Queue      ports.PendingQueue
	Settler    *settlement.Settler
	Admission  ports.Admission
	MaxPending int
	Metrics    *observability.Metrics
}

func (t *PendingSettlementTask) Name() string { return "pending_settlement_replay" }

func (t *PendingSettlementTask) Run(ctx context.Context) error {
	if t.Queue == nil || t.Settler == nil {
		return nil
	}
	items, err := t.Queue.Peek()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		if t.Admission != nil {
			if paused, _ := t.Admission.IsGlobalPaused(ctx); paused {
				_ = t.Admission.SetGlobalPaused(ctx, false)
			}
		}
		return nil
	}

	var remaining []ports.PendingSettlement
	for _, item := range items {
		if ctx.Err() != nil {
			remaining = append(remaining, item)
			continue
		}
		if err := t.Settler.ReplayItem(ctx, item); err != nil {
			item.Attempts++
			remaining = append(remaining, item)
		}
	}
	if err := t.Queue.ReplaceAll(remaining); err != nil {
		return err
	}
	if t.Admission != nil {
		if t.MaxPending > 0 && len(remaining) >= t.MaxPending {
			_ = t.Admission.SetGlobalPaused(ctx, true)
		} else if len(remaining) < t.MaxPending {
			_ = t.Admission.SetGlobalPaused(ctx, false)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Task 2: D1 按月分区预建（当月 + 下 2 个月，监控 DEFAULT 分区）
// ---------------------------------------------------------------------------

type PartitionTask struct {
	Ledger  ports.LedgerRepository
	Metrics *observability.Metrics
	Now     func() time.Time
	lastDay string
}

func (t *PartitionTask) Name() string { return "monthly_partition_precreate" }

func (t *PartitionTask) Run(ctx context.Context) error {
	if t.Ledger == nil {
		return nil
	}
	nowFn := t.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	dayKey := now.Format("2006-01-02")
	if t.lastDay == dayKey {
		return nil
	}

	base := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	months := []time.Time{base, base.AddDate(0, 1, 0), base.AddDate(0, 2, 0)}
	if err := t.Ledger.EnsureMonthlyPartitions(ctx, months); err != nil {
		return err
	}
	if n, err := t.Ledger.DefaultPartitionCount(ctx); err == nil && n > 0 && t.Metrics != nil {
		t.Metrics.RecordAlert("warn", "default_partition_non_empty", "call_records_default 分区存在未归档数据")
	}
	t.lastDay = dayKey
	return nil
}

// ---------------------------------------------------------------------------
// Task 3: D3 渠道探针/熔断半开恢复（限量低成本）
// ---------------------------------------------------------------------------

type ChannelHealthTask struct {
	Channels ports.ChannelRepository
	Upstream ports.Upstream
	Cooldown time.Duration
	Now      func() time.Time
}

func (t *ChannelHealthTask) Name() string { return "channel_health_probe" }

func (t *ChannelHealthTask) Run(ctx context.Context) error {
	if t.Channels == nil || t.Upstream == nil {
		return nil
	}
	nowFn := t.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	chs, err := t.Channels.List(ctx)
	if err != nil {
		return err
	}
	for _, ch := range chs {
		if ch.Healthy {
			continue
		}
		if ch.CooldownUntil != nil && now.Before(*ch.CooldownUntil) {
			continue
		}
		// 仅探针已到冷却期的熔断渠道（限量）
		if err := t.Upstream.Probe(ctx, ch); err == nil {
			_ = t.Channels.UpdateHealth(ctx, ch.ID, true, 0, nil)
		} else {
			cd := t.Cooldown
			if cd <= 0 {
				cd = 30 * time.Second
			}
			next := now.Add(cd)
			_ = t.Channels.UpdateHealth(ctx, ch.ID, false, ch.ConsecutiveFailures+1, &next)
		}
	}
	return nil
}
