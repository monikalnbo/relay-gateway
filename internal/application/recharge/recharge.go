package recharge

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Recharger 编排充值/赠送/退款与余额重建：先写 PG 流水，再原子更新 Redis 余额。
type Recharger struct {
	Ledger    ports.LedgerRepository
	Customers ports.CustomerRepository
	Options   ports.OptionsRepository
	Admission ports.Admission
	Audit     ports.AuditRepository
}

// Credit 为客户入账（kind: gift|recharge|refund）。欠费抵扣后若余额 >= 0 自动恢复 active（冻结态保持冻结）。
func (r *Recharger) Credit(ctx context.Context, customerID int64, amount money.MicroYuan, kind, note string, operatorID int64, clientIP, reqID string) (money.MicroYuan, error) {
	if amount <= 0 {
		return 0, shared.NewParamError("amount_micro", "入账金额必须为正整数微元")
	}
	if kind != "gift" && kind != "recharge" && kind != "refund" {
		return 0, shared.NewParamError("kind", "kind 仅支持 gift|recharge|refund")
	}
	cust, err := r.Customers.GetByID(ctx, customerID)
	if err != nil {
		return 0, err
	}

	// Step 1: 先落 PG 流水
	after, err := r.Ledger.AppendCredit(ctx, customerID, amount, kind, note, operatorID)
	if err != nil {
		return 0, err
	}

	// 若原为欠费且现已 >= 0，恢复 active（不自动解冻 frozen）
	nextStatus := customer.StatusFromBalance(cust.Status, after)
	if nextStatus != cust.Status {
		_ = r.Customers.UpdateStatus(ctx, customerID, nextStatus, false)
	}

	// Step 2: 原子更新 Redis 实时余额
	if r.Admission != nil {
		if _, err := r.Admission.Credit(ctx, customerID, amount); err != nil {
			// 若 Redis 不存在或失败，直接回写 PG 最新余额
			if setErr := r.Admission.SetBalance(ctx, customerID, after); setErr != nil {
				_ = r.Customers.SetSyncDirty(ctx, customerID, true)
				_ = r.Admission.SetSyncDirty(ctx, customerID, true)
				return after, fmt.Errorf("pg credited (%d) but redis sync failed: %w", after, setErr)
			}
		}
	}

	// 邀请返利（仅针对真实 recharge 且启用了 Aff）
	if kind == "recharge" && r.Options != nil && cust.InviterID != nil && *cust.InviterID > 0 && *cust.InviterID != customerID {
		if opts, oErr := r.Options.GetOptions(ctx); oErr == nil && opts.AffEnabled && opts.AffCommissionPermille > 0 {
			reward := money.MicroYuan((amount.Int64() * opts.AffCommissionPermille) / 1000)
			if reward > 0 {
				if invAfter, gErr := r.Customers.GrantAffReward(ctx, *cust.InviterID, reward, fmt.Sprintf("下级客户 #%d 充值返利", customerID), customerID); gErr == nil && r.Admission != nil {
					if _, cErr := r.Admission.Credit(ctx, *cust.InviterID, reward); cErr != nil {
						_ = r.Admission.SetBalance(ctx, *cust.InviterID, invAfter)
					}
				}
			}
		}
	}

	if r.Audit != nil {
		detail, _ := json.Marshal(map[string]any{
			"kind":                kind,
			"amount_micro":        amount,
			"balance_after_micro": after,
			"note":                note,
		})
		_ = r.Audit.Append(ctx, ports.AuditEntry{
			ActorID:    operatorID,
			ActorRole:  "admin",
			Action:     "customer." + kind,
			TargetType: "customer",
			TargetID:   fmt.Sprintf("%d", customerID),
			DetailJSON: string(detail),
			ClientIP:   clientIP,
			RequestID:  reqID,
			CreatedAt:  time.Now().UTC(),
		})
	}
	return after, nil
}

// RebuildBalance A2: 按 PG 权威余额重建 Redis 投影并清除 sync_dirty 暂停标记。
func (r *Recharger) RebuildBalance(ctx context.Context, customerID int64, actorID int64, clientIP, reqID string) (money.MicroYuan, error) {
	cust, err := r.Customers.GetByID(ctx, customerID)
	if err != nil {
		return 0, err
	}
	if err := r.Admission.SetBalance(ctx, customerID, cust.Balance); err != nil {
		return 0, err
	}
	_ = r.Admission.ClearStaleLeases(ctx, customerID)
	if err := r.Admission.SetSyncDirty(ctx, customerID, false); err != nil {
		return 0, err
	}
	if err := r.Customers.SetSyncDirty(ctx, customerID, false); err != nil {
		return 0, err
	}
	nextStatus := customer.StatusFromBalance(cust.Status, cust.Balance)
	if nextStatus != cust.Status {
		_ = r.Customers.UpdateStatus(ctx, customerID, nextStatus, false)
	}
	if r.Audit != nil {
		detail, _ := json.Marshal(map[string]any{"rebuilt_balance_micro": cust.Balance})
		_ = r.Audit.Append(ctx, ports.AuditEntry{
			ActorID:    actorID,
			ActorRole:  "admin",
			Action:     "customer.rebuild_balance",
			TargetType: "customer",
			TargetID:   fmt.Sprintf("%d", customerID),
			DetailJSON: string(detail),
			ClientIP:   clientIP,
			RequestID:  reqID,
			CreatedAt:  time.Now().UTC(),
		})
	}
	return cust.Balance, nil
}
