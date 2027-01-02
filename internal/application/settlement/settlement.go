package settlement

import (
	"context"
	"errors"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/observability"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Settler 编排结算用例：严格保证“PG 先落账（request_id 幂等）→ Redis 后扣减”。
// - PG 失败：写入持久化待结算队列（A3），积压超阈值触发全局暂停准入。
// - PG 成功但 Redis 失败：立即标记客户 sync_dirty 暂停其新准入（A2），入队等待 worker 扣减/重建。
type Settler struct {
	Ledger     ports.LedgerRepository
	Customers  ports.CustomerRepository
	Admission  ports.Admission
	Queue      ports.PendingQueue
	Metrics    *observability.Metrics
	Logger     ports.Logger
	MaxPending int
}

// Input 单次结算请求。
type Input struct {
	RequestID             requestid.ID
	CustomerID            int64
	TokenID               int64
	InvalidateTokenPrefix string // 非空时结算后失效令牌缓存（如单令牌独立限额启用时）
	CostMicro             money.MicroYuan
	IsEstimated           bool
	Note                  string
	Record                ports.CallRecord
}

// Result 单次结算结果。
type Result struct {
	Duplicate    bool
	BalanceAfter money.MicroYuan
	Queued       bool
	SyncDirty    bool
}

// Settle 执行“先 PG 后 Redis”幂等结算。
func (s *Settler) Settle(ctx context.Context, in Input) (Result, error) {
	res := Result{}
	if in.CostMicro < 0 {
		in.CostMicro = 0
	}

	// Step 1: PostgreSQL 先落账（request_id 唯一约束保证幂等，并同事务累计 token.used_micro）
	balAfter, pgErr := s.Ledger.AppendConsumptionForToken(ctx, in.RequestID, in.CustomerID, in.TokenID, in.CostMicro, in.IsEstimated, in.Note)
	if pgErr != nil && !errors.Is(pgErr, shared.ErrDuplicate) {
		s.incSettlementFail()
		s.logError(in.RequestID.String(), "pg ledger write failed; enqueueing pending settlement", map[string]any{
			"customer_id": in.CustomerID,
			"cost_micro":  in.CostMicro,
			"error":       pgErr.Error(),
		})
		// A3: PG 失败立即落盘待结算队列（fsync）
		if s.Queue != nil {
			recCopy := in.Record
			if qErr := s.Queue.Enqueue(ports.PendingSettlement{
				RequestID:   in.RequestID,
				CustomerID:  in.CustomerID,
				TokenID:     in.TokenID,
				CostMicro:   in.CostMicro,
				IsEstimated: in.IsEstimated,
				Note:        in.Note,
				Record:      &recCopy,
				EnqueuedAt:  time.Now().UTC(),
				Attempts:    1,
			}); qErr != nil {
				s.recordAlert("critical", "queue_write_failed", "待结算队列写入失败: "+qErr.Error())
				// Fail-closed：队列也写不进去立刻全局暂停新计费准入
				_ = s.Admission.SetGlobalPaused(ctx, true)
				return res, qErr
			}
			res.Queued = true
			if s.MaxPending > 0 && s.Queue.Count() >= s.MaxPending {
				s.recordAlert("critical", "queue_backlog_high", "待结算队列积压超阈值，已全局暂停新准入")
				_ = s.Admission.SetGlobalPaused(ctx, true)
			}
		}
		// 即使 PG 暂时失败，也先尝试释放占位前标记客户暂停（A2 fail-closed，不白嫖窗口）
		if s.Admission != nil {
			_ = s.Admission.SetSyncDirty(ctx, in.CustomerID, true)
		}
		return res, pgErr
	}

	if errors.Is(pgErr, shared.ErrDuplicate) {
		res.Duplicate = true
	} else {
		res.BalanceAfter = balAfter
		if balAfter.Negative() && s.Customers != nil {
			_ = s.Customers.UpdateStatus(ctx, in.CustomerID, "arrears", false)
		}
	}

	// 调用元数据落表（失败不回滚账本，但必须记告警）
	if in.Record.RequestID != "" {
		if err := s.Ledger.InsertCallRecord(ctx, in.Record); err != nil {
			s.recordAlert("warn", "call_record_write_failed", "调用元数据写入失败: "+in.Record.RequestID)
		}
	}

	// Step 2: PG 成功后扣减 Redis 实时余额 + 释放占位（deduct.lua 按 request_id 幂等）
	if s.Admission != nil {
		if in.InvalidateTokenPrefix != "" {
			_ = s.Admission.InvalidateToken(ctx, in.InvalidateTokenPrefix)
		}
		_, redisAfter, rErr := s.Admission.Deduct(ctx, in.RequestID, in.CustomerID, in.TokenID, in.CostMicro)
		if rErr != nil {
			// A2: PG 成功但 Redis 扣减失败 → 立刻关闭该客户准入窗口！
			res.SyncDirty = true
			s.incRedisSyncFail()
			s.recordAlert("error", "redis_deduct_failed", "PG 落账成功但 Redis 扣减失败，已暂停客户准入")
			if s.Customers != nil {
				_ = s.Customers.SetSyncDirty(ctx, in.CustomerID, true)
			}
			_ = s.Admission.SetSyncDirty(ctx, in.CustomerID, true)
			if s.Queue != nil {
				_ = s.Queue.Enqueue(ports.PendingSettlement{
					RequestID:     in.RequestID,
					CustomerID:    in.CustomerID,
					TokenID:       in.TokenID,
					CostMicro:     in.CostMicro,
					IsEstimated:   in.IsEstimated,
					Note:          in.Note,
					EnqueuedAt:    time.Now().UTC(),
					Attempts:      1,
					NeedRedisOnly: true,
				})
			}
			return res, rErr
		}
		if res.Duplicate {
			res.BalanceAfter = redisAfter
		}
	}
	return res, nil
}

// ReplayItem 供 worker 重放待结算条目（幂等）。
func (s *Settler) ReplayItem(ctx context.Context, item ports.PendingSettlement) error {
	if !item.NeedRedisOnly {
		balAfter, err := s.Ledger.AppendConsumptionForToken(ctx, item.RequestID, item.CustomerID, item.TokenID, item.CostMicro, item.IsEstimated, item.Note)
		if err != nil && !errors.Is(err, shared.ErrDuplicate) {
			return err
		}
		if err == nil && balAfter.Negative() && s.Customers != nil {
			_ = s.Customers.UpdateStatus(ctx, item.CustomerID, "arrears", false)
		}
		if item.Record != nil && item.Record.RequestID != "" {
			_ = s.Ledger.InsertCallRecord(ctx, *item.Record)
		}
	}

	// PG 确认已落账 → 执行 Redis 幂等扣减或按 PG 余额重建
	if s.Admission != nil {
		if item.NeedRedisOnly {
			cust, err := s.Customers.GetByID(ctx, item.CustomerID)
			if err != nil {
				return err
			}
			if err := s.Admission.SetBalance(ctx, item.CustomerID, cust.Balance); err != nil {
				return err
			}
			_ = s.Admission.Release(ctx, item.RequestID, item.CustomerID, item.TokenID)
		} else {
			if _, _, err := s.Admission.Deduct(ctx, item.RequestID, item.CustomerID, item.TokenID, item.CostMicro); err != nil {
				return err
			}
		}
		if s.Customers != nil {
			_ = s.Customers.SetSyncDirty(ctx, item.CustomerID, false)
		}
		_ = s.Admission.SetSyncDirty(ctx, item.CustomerID, false)
	}
	return nil
}

func (s *Settler) incSettlementFail() {
	if s.Metrics != nil {
		s.Metrics.SettlementFailures.Add(1)
	}
}

func (s *Settler) incRedisSyncFail() {
	if s.Metrics != nil {
		s.Metrics.RedisSyncFailures.Add(1)
	}
}

func (s *Settler) recordAlert(level, code, msg string) {
	if s.Metrics != nil {
		s.Metrics.RecordAlert(level, code, msg)
	}
}

func (s *Settler) logError(reqID, msg string, fields map[string]any) {
	if s.Logger != nil {
		s.Logger.Error("settlement", reqID, msg, fields)
	}
}
