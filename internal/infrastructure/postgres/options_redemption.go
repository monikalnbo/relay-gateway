package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

func (s *Store) Options() *OptionsStore       { return &OptionsStore{db: s.db} }
func (s *Store) Redemptions() *RedemptionStore { return &RedemptionStore{db: s.db} }

type OptionsStore struct{ db *sql.DB }

func (os *OptionsStore) GetOptions(ctx context.Context) (ports.SystemOptions, error) {
	opts := ports.DefaultSystemOptions()
	rows, err := os.db.QueryContext(ctx, `SELECT option_key, option_value FROM system_options`)
	if err != nil {
		return opts, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return opts, err
		}
		switch k {
		case "site_name":
			if v != "" {
				opts.SiteName = v
			}
		case "site_notice":
			opts.SiteNotice = v
		case "register_enabled":
			opts.RegisterEnabled = v == "true" || v == "1"
		case "register_require_email":
			opts.RegisterRequireEmail = v == "true" || v == "1"
		case "register_require_invite":
			opts.RegisterRequireInvite = v == "true" || v == "1"
		case "register_default_group_id":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				opts.RegisterDefaultGroup = n
			}
		case "register_gift_micro":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				opts.RegisterGiftMicro = n
			}
		case "register_ip_limit_per_hour":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				opts.RegisterIPLimitPerHr = n
			}
		case "register_gift_max_per_ip_day":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				opts.RegisterGiftMaxPerIP = n
			}
		case "aff_enabled":
			opts.AffEnabled = v == "true" || v == "1"
		case "aff_commission_permille":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				opts.AffCommissionPermille = n
			}
		}
	}
	return opts, rows.Err()
}

func (os *OptionsStore) SetOptions(ctx context.Context, opts ports.SystemOptions) error {
	pairs := map[string]string{
		"site_name":                    strings.TrimSpace(opts.SiteName),
		"site_notice":                  opts.SiteNotice,
		"register_enabled":             strconv.FormatBool(opts.RegisterEnabled),
		"register_require_email":       strconv.FormatBool(opts.RegisterRequireEmail),
		"register_require_invite":      strconv.FormatBool(opts.RegisterRequireInvite),
		"register_default_group_id":    strconv.FormatInt(opts.RegisterDefaultGroup, 10),
		"register_gift_micro":          strconv.FormatInt(opts.RegisterGiftMicro, 10),
		"register_ip_limit_per_hour":   strconv.Itoa(opts.RegisterIPLimitPerHr),
		"register_gift_max_per_ip_day": strconv.Itoa(opts.RegisterGiftMaxPerIP),
		"aff_enabled":                  strconv.FormatBool(opts.AffEnabled),
		"aff_commission_permille":      strconv.FormatInt(opts.AffCommissionPermille, 10),
	}
	tx, err := os.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range pairs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO system_options(option_key, option_value, updated_at)
			 VALUES ($1, $2, now())
			 ON CONFLICT (option_key) DO UPDATE SET option_value = EXCLUDED.option_value, updated_at = now()`,
			k, v,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type RedemptionStore struct{ db *sql.DB }

func (rs *RedemptionStore) CreateBatch(ctx context.Context, items []ports.RedemptionCode) ([]ports.RedemptionCode, error) {
	tx, err := rs.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := make([]ports.RedemptionCode, 0, len(items))
	for _, it := range items {
		err := tx.QueryRowContext(ctx,
			`INSERT INTO redemption_codes(name, code, amount_micro, status, created_by)
			 VALUES ($1, $2, $3, 'unused', $4)
			 RETURNING code_id, created_at`,
			it.Name, it.Code, it.AmountMicro.Int64(), it.CreatedBy,
		).Scan(&it.ID, &it.CreatedAt)
		if err != nil {
			return nil, err
		}
		it.Status = "unused"
		it.AmountYuan = it.AmountMicro.FormatYuan()
		out = append(out, it)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (rs *RedemptionStore) List(ctx context.Context, status string, limit, offset int) ([]ports.RedemptionCode, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := rs.db.QueryContext(ctx,
		`SELECT code_id, name, code, amount_micro, status, created_by, used_by, used_at, created_at
		 FROM redemption_codes
		 WHERE ($1 = '' OR status = $1)
		 ORDER BY code_id DESC LIMIT $2 OFFSET $3`,
		strings.TrimSpace(status), limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.RedemptionCode
	for rows.Next() {
		var rc ports.RedemptionCode
		var amt int64
		var usedBy sql.NullInt64
		var usedAt sql.NullTime
		if err := rows.Scan(&rc.ID, &rc.Name, &rc.Code, &amt, &rc.Status, &rc.CreatedBy, &usedBy, &usedAt, &rc.CreatedAt); err != nil {
			return nil, err
		}
		rc.AmountMicro = money.MicroYuan(amt)
		rc.AmountYuan = rc.AmountMicro.FormatYuan()
		if usedBy.Valid {
			v := usedBy.Int64
			rc.UsedBy = &v
		}
		if usedAt.Valid {
			v := usedAt.Time
			rc.UsedAt = &v
		}
		// 已使用的兑换码在列表返回时脱敏后半段，仅未使用的可复制发放
		if rc.Status == "used" && len(rc.Code) > 16 {
			rc.Code = rc.Code[:14] + "****"
		}
		out = append(out, rc)
	}
	return out, rows.Err()
}

func (rs *RedemptionStore) Disable(ctx context.Context, id int64) error {
	res, err := rs.db.ExecContext(ctx,
		`UPDATE redemption_codes SET status = 'disabled' WHERE code_id = $1 AND status = 'unused'`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.NewSafeError(shared.ErrConflict, "兑换码不存在或已被使用/禁用")
	}
	return nil
}

func (rs *RedemptionStore) Redeem(ctx context.Context, code string, customerID int64, affEnabled bool, affPermille int64) (money.MicroYuan, money.MicroYuan, int64, money.MicroYuan, error) {
	tx, err := rs.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer tx.Rollback()

	var codeID, amtMicro int64
	var codeName, status string
	err = tx.QueryRowContext(ctx,
		`SELECT code_id, name, amount_micro, status
		 FROM redemption_codes WHERE code = $1 FOR UPDATE`,
		strings.TrimSpace(code),
	).Scan(&codeID, &codeName, &amtMicro, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, 0, shared.NewSafeError(shared.ErrNotFound, "兑换码无效")
	}
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if status != "unused" {
		return 0, 0, 0, 0, shared.NewSafeError(shared.ErrConflict, "兑换码已使用或已失效")
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE redemption_codes SET status = 'used', used_by = $1, used_at = now() WHERE code_id = $2`,
		customerID, codeID,
	); err != nil {
		return 0, 0, 0, 0, err
	}

	var balAfter int64
	var curStatus string
	var inviter sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT balance_micro, status, inviter_id FROM customers WHERE customer_id = $1 FOR UPDATE`,
		customerID,
	).Scan(&balAfter, &curStatus, &inviter)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	newBal := balAfter + amtMicro
	nextStatus := curStatus
	if curStatus != "frozen" {
		if newBal < 0 {
			nextStatus = "arrears"
		} else {
			nextStatus = "active"
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE customers SET balance_micro = $1, status = $2, updated_at = now() WHERE customer_id = $3`,
		newBal, nextStatus, customerID,
	); err != nil {
		return 0, 0, 0, 0, err
	}

	note := "兑换码充值"
	if codeName != "" {
		note = fmt.Sprintf("兑换码充值(%s)", codeName)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ledger(customer_id, kind, amount_micro, balance_after_micro, is_estimated, note)
		 VALUES ($1, 'redemption', $2, $3, FALSE, $4)`,
		customerID, amtMicro, newBal, note,
	); err != nil {
		return 0, 0, 0, 0, err
	}

	var invID int64
	var affMicro int64
	if affEnabled && inviter.Valid && inviter.Int64 > 0 && inviter.Int64 != customerID && affPermille > 0 {
		affMicro = (amtMicro * affPermille) / 1000
		if affMicro > 0 {
			var invBal int64
			var invStatus string
			err = tx.QueryRowContext(ctx,
				`SELECT balance_micro, status FROM customers WHERE customer_id = $1 FOR UPDATE`,
				inviter.Int64,
			).Scan(&invBal, &invStatus)
			if err == nil {
				nextInvBal := invBal + affMicro
				nextInvStatus := invStatus
				if invStatus != "frozen" && nextInvBal >= 0 {
					nextInvStatus = "active"
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE customers SET balance_micro = $1, status = $2, aff_total_micro = aff_total_micro + $3, updated_at = now()
					 WHERE customer_id = $4`,
					nextInvBal, nextInvStatus, affMicro, inviter.Int64,
				); err != nil {
					return 0, 0, 0, 0, err
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO ledger(customer_id, kind, amount_micro, balance_after_micro, is_estimated, note, operator_id)
					 VALUES ($1, 'aff_reward', $2, $3, FALSE, $4, $5)`,
					inviter.Int64, affMicro, nextInvBal, fmt.Sprintf("下级客户 #%d 卡密兑换返利", customerID), customerID,
				); err != nil {
					return 0, 0, 0, 0, err
				}
				invID = inviter.Int64
			} else {
				affMicro = 0
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, 0, 0, err
	}
	return money.MicroYuan(amtMicro), money.MicroYuan(newBal), invID, money.MicroYuan(affMicro), nil
}

// unused time import guard
var _ = time.UTC
