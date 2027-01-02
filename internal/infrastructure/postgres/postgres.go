package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Store PostgreSQL 仓储实现（参数化 SQL、短事务、固定加锁顺序、白名单分区名）。
type Store struct {
	db *sql.DB
}

func New(ctx context.Context, dsn string, maxOpen, maxIdle int) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("postgres: empty DSN")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	if maxOpen > 0 {
		db.SetMaxOpenConns(maxOpen)
	}
	if maxIdle > 0 {
		db.SetMaxIdleConns(maxIdle)
	}
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres ping: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error                 { return s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}

func nullableIP(raw string) sql.NullString {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return sql.NullString{}
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		return sql.NullString{String: addr.Unmap().String(), Valid: true}
	}
	return sql.NullString{}
}

// ---------------------------------------------------------------------------
// LedgerRepository
// ---------------------------------------------------------------------------

func (s *Store) AppendConsumption(ctx context.Context, id requestid.ID, customerID int64, cost money.MicroYuan, isEstimated bool, note string) (money.MicroYuan, error) {
	return s.AppendConsumptionForToken(ctx, id, customerID, 0, cost, isEstimated, note)
}

func (s *Store) AppendConsumptionForToken(ctx context.Context, id requestid.ID, customerID, tokenID int64, cost money.MicroYuan, isEstimated bool, note string) (money.MicroYuan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var inserted string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO settled_requests(request_id, customer_id, cost_micro, is_estimated)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (request_id) DO NOTHING
		 RETURNING request_id`,
		id.String(), customerID, cost.Int64(), isEstimated,
	).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, shared.ErrDuplicate
	}
	if err != nil {
		return 0, err
	}

	var balAfter int64
	err = tx.QueryRowContext(ctx,
		`UPDATE customers
		 SET balance_micro = balance_micro - $1, updated_at = now()
		 WHERE customer_id = $2
		 RETURNING balance_micro`,
		cost.Int64(), customerID,
	).Scan(&balAfter)
	if err != nil {
		return 0, err
	}

	if tokenID > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE tokens SET used_micro = used_micro + $1, last_used_at = now() WHERE token_id = $2`,
			cost.Int64(), tokenID,
		); err != nil {
			return 0, err
		}
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO ledger(request_id, customer_id, kind, amount_micro, balance_after_micro, is_estimated, note)
		 VALUES ($1, $2, 'consumption', $3, $4, $5, $6)`,
		id.String(), customerID, -cost.Int64(), balAfter, isEstimated, note,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, shared.ErrDuplicate
		}
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return money.MicroYuan(balAfter), nil
}

func (s *Store) AppendCredit(ctx context.Context, customerID int64, amount money.MicroYuan, kind, note string, operatorID int64) (money.MicroYuan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var balAfter int64
	err = tx.QueryRowContext(ctx,
		`UPDATE customers
		 SET balance_micro = balance_micro + $1, updated_at = now()
		 WHERE customer_id = $2
		 RETURNING balance_micro`,
		amount.Int64(), customerID,
	).Scan(&balAfter)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, shared.ErrNotFound
	}
	if err != nil {
		return 0, err
	}

	var op sql.NullInt64
	if operatorID > 0 {
		op = sql.NullInt64{Int64: operatorID, Valid: true}
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO ledger(customer_id, kind, amount_micro, balance_after_micro, is_estimated, note, operator_id)
		 VALUES ($1, $2, $3, $4, FALSE, $5, $6)`,
		customerID, kind, amount.Int64(), balAfter, note, op,
	)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return money.MicroYuan(balAfter), nil
}

func (s *Store) ListLedger(ctx context.Context, customerID int64, limit, offset int) ([]ports.LedgerItem, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT ledger_id, request_id, customer_id, kind, amount_micro, balance_after_micro, is_estimated, note, operator_id, created_at
		 FROM ledger
		 WHERE customer_id = $1
		 ORDER BY ledger_id DESC
		 LIMIT $2 OFFSET $3`,
		customerID, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ports.LedgerItem
	for rows.Next() {
		var it ports.LedgerItem
		var reqID sql.NullString
		var op sql.NullInt64
		var amt, after int64
		if err := rows.Scan(&it.ID, &reqID, &it.CustomerID, &it.Kind, &amt, &after, &it.IsEstimated, &it.Note, &op, &it.CreatedAt); err != nil {
			return nil, err
		}
		it.RequestID = reqID.String
		it.Amount = money.MicroYuan(amt)
		it.BalanceAfter = money.MicroYuan(after)
		it.OperatorID = op.Int64
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) InsertCallRecord(ctx context.Context, rec ports.CallRecord) error {
	var grpID, chID sql.NullInt64
	if rec.GroupID > 0 {
		grpID = sql.NullInt64{Int64: rec.GroupID, Valid: true}
	}
	if rec.ChannelID > 0 {
		chID = sql.NullInt64{Int64: rec.ChannelID, Valid: true}
	}
	ip := nullableIP(rec.ClientIP)
	var errCode sql.NullString
	if rec.ErrorCode != "" {
		errCode = sql.NullString{String: rec.ErrorCode, Valid: true}
	}
	var fb sql.NullInt32
	if rec.FirstByteMS > 0 {
		fb = sql.NullInt32{Int32: int32(rec.FirstByteMS), Valid: true}
	}
	var fin sql.NullTime
	if rec.FinishedAt != nil {
		fin = sql.NullTime{Time: *rec.FinishedAt, Valid: true}
	}
	created := rec.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO call_records(
			request_id, customer_id, token_id, protocol, model, group_id, channel_id,
			estimated_micro, actual_micro, input_tokens, output_tokens, is_estimated,
			client_ip, status, error_code, first_byte_ms, created_at, finished_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		rec.RequestID, rec.CustomerID, rec.TokenID, string(rec.Protocol), rec.Model, grpID, chID,
		rec.EstimatedMicro.Int64(), rec.ActualMicro.Int64(), rec.InputTokens, rec.OutputTokens, rec.IsEstimated,
		ip, rec.Status, errCode, fb, created, fin,
	)
	return err
}

func (s *Store) ListBills(ctx context.Context, customerID int64, status string, limit, offset int) ([]ports.CallRecord, error) {
	return s.SearchBills(ctx, ports.BillFilter{
		CustomerID: customerID,
		Status:     status,
		Limit:      limit,
		Offset:     offset,
	})
}

func (s *Store) SearchBills(ctx context.Context, f ports.BillFilter) ([]ports.CallRecord, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	var fromNull, toNull sql.NullTime
	if f.From != nil {
		fromNull = sql.NullTime{Time: *f.From, Valid: true}
	}
	if f.To != nil {
		toNull = sql.NullTime{Time: *f.To, Valid: true}
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT request_id, customer_id, token_id, protocol, model, group_id, channel_id,
		        estimated_micro, actual_micro, input_tokens, output_tokens, is_estimated,
		        COALESCE(host(client_ip), ''), status, COALESCE(error_code, ''), COALESCE(first_byte_ms, 0), created_at, finished_at
		 FROM call_records
		 WHERE ($1 = 0 OR customer_id = $1)
		   AND ($2 = 0 OR group_id = $2)
		   AND ($3 = 0 OR channel_id = $3)
		   AND ($4 = 0 OR token_id = $4)
		   AND ($5 = '' OR model = $5)
		   AND ($6 = '' OR protocol = $6)
		   AND ($7 = '' OR status = $7)
		   AND ($8 = '' OR request_id = $8)
		   AND ($9::timestamptz IS NULL OR created_at >= $9)
		   AND ($10::timestamptz IS NULL OR created_at <= $10)
		 ORDER BY created_at DESC
		 LIMIT $11 OFFSET $12`,
		f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol, f.Status, f.RequestID, fromNull, toNull, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ports.CallRecord
	for rows.Next() {
		rec, err := scanCallRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) GetBillByRequestID(ctx context.Context, customerID int64, reqID string) (ports.CallRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT request_id, customer_id, token_id, protocol, model, group_id, channel_id,
		        estimated_micro, actual_micro, input_tokens, output_tokens, is_estimated,
		        COALESCE(host(client_ip), ''), status, COALESCE(error_code, ''), COALESCE(first_byte_ms, 0), created_at, finished_at
		 FROM call_records
		 WHERE customer_id = $1 AND request_id = $2
		 ORDER BY created_at DESC
		 LIMIT 1`,
		customerID, reqID,
	)
	rec, err := scanCallRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.CallRecord{}, shared.ErrNotFound
	}
	return rec, err
}

type rowScanner interface{ Scan(dest ...any) error }

func scanCallRecord(sc rowScanner) (ports.CallRecord, error) {
	var rec ports.CallRecord
	var proto string
	var grpID, chID sql.NullInt64
	var est, act int64
	var fin sql.NullTime
	err := sc.Scan(
		&rec.RequestID, &rec.CustomerID, &rec.TokenID, &proto, &rec.Model, &grpID, &chID,
		&est, &act, &rec.InputTokens, &rec.OutputTokens, &rec.IsEstimated,
		&rec.ClientIP, &rec.Status, &rec.ErrorCode, &rec.FirstByteMS, &rec.CreatedAt, &fin,
	)
	if err != nil {
		return rec, err
	}
	rec.Protocol = protocol.Kind(proto)
	rec.GroupID = grpID.Int64
	rec.ChannelID = chID.Int64
	rec.EstimatedMicro = money.MicroYuan(est)
	rec.ActualMicro = money.MicroYuan(act)
	if fin.Valid {
		t := fin.Time
		rec.FinishedAt = &t
	}
	return rec, nil
}

var partitionNamePattern = regexp.MustCompile(`^call_records_\d{4}_\d{2}$`)

// EnsureMonthlyPartitions D1: 仅接受受控月份白名单表名；若该月已有行落入 DEFAULT 分区，先安全迁移再建分区。
func (s *Store) EnsureMonthlyPartitions(ctx context.Context, months []time.Time) error {
	for _, m := range months {
		start := time.Date(m.Year(), m.Month(), 1, 0, 0, 0, 0, time.UTC)
		end := start.AddDate(0, 1, 0)
		partName := fmt.Sprintf("call_records_%04d_%02d", start.Year(), start.Month())
		if !partitionNamePattern.MatchString(partName) {
			return fmt.Errorf("invalid partition name %q", partName)
		}

		// 若表已存在则跳过
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, partName).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		// 检查 DEFAULT 分区是否有该区间记录，有则暂存移出以便 ATTACH/CREATE 不报错
		var defOverlap int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM call_records_default WHERE created_at >= $1 AND created_at < $2`,
			start, end,
		).Scan(&defOverlap); err != nil {
			_ = tx.Rollback()
			return err
		}
		if defOverlap > 0 {
			if _, err := tx.ExecContext(ctx,
				`CREATE TEMP TABLE tmp_migrate_call_records ON COMMIT DROP AS
				 SELECT * FROM call_records_default WHERE created_at >= $1 AND created_at < $2`,
				start, end,
			); err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM call_records_default WHERE created_at >= $1 AND created_at < $2`,
				start, end,
			); err != nil {
				_ = tx.Rollback()
				return err
			}
		}

		ddl := fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF call_records FOR VALUES FROM ('%s') TO ('%s')`,
			partName,
			start.Format("2006-01-02"),
			end.Format("2006-01-02"),
		)
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			_ = tx.Rollback()
			return err
		}
		if defOverlap > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO call_records SELECT * FROM tmp_migrate_call_records`); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) DefaultPartitionCount(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM call_records_default`).Scan(&n)
	return n, err
}

// ---------------------------------------------------------------------------
// StatsRepository (细粒度多维统计查询)
// ---------------------------------------------------------------------------

func (s *Store) Stats() *StatsStore { return &StatsStore{db: s.db} }

type StatsStore struct{ db *sql.DB }

func (ss *StatsStore) GetOverview(ctx context.Context, f ports.StatsFilter, includeAdminDimensions bool) (ports.StatsOverview, error) {
	var out ports.StatsOverview

	// 1. Summary
	var sum ports.StatsSummary
	var actualSum, estSum int64
	var avgFB, p95FB float64
	err := ss.db.QueryRowContext(ctx,
		`SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE status = 'ok'),
			COUNT(*) FILTER (WHERE status = 'failed'),
			COUNT(*) FILTER (WHERE status = 'disconnected'),
			COUNT(*) FILTER (WHERE status = 'insufficient_balance'),
			COUNT(*) FILTER (WHERE status = 'busy'),
			COUNT(*) FILTER (WHERE status = 'invalid_request'),
			COUNT(*) FILTER (WHERE is_estimated),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(actual_micro), 0),
			COALESCE(SUM(estimated_micro), 0),
			COALESCE(AVG(first_byte_ms) FILTER (WHERE first_byte_ms > 0), 0),
			COALESCE(PERCENTILE_DISC(0.95) WITHIN GROUP (ORDER BY first_byte_ms) FILTER (WHERE first_byte_ms > 0), 0)
		 FROM call_records
		 WHERE created_at >= $1 AND created_at <= $2
		   AND ($3 = 0 OR customer_id = $3)
		   AND ($4 = 0 OR group_id = $4)
		   AND ($5 = 0 OR channel_id = $5)
		   AND ($6 = 0 OR token_id = $6)
		   AND ($7 = '' OR model = $7)
		   AND ($8 = '' OR protocol = $8)`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	).Scan(
		&sum.TotalCalls, &sum.OKCalls, &sum.FailedCalls, &sum.DisconnectedCalls,
		&sum.InsufficientBalanceCalls, &sum.BusyCalls, &sum.InvalidRequestCalls, &sum.EstimatedCalls,
		&sum.TotalInputTokens, &sum.TotalOutputTokens, &actualSum, &estSum, &avgFB, &p95FB,
	)
	if err != nil {
		return out, err
	}
	sum.TotalActualMicro = money.MicroYuan(actualSum)
	sum.TotalActualYuan = sum.TotalActualMicro.FormatYuan()
	sum.TotalEstimatedMicro = money.MicroYuan(estSum)
	sum.AvgFirstByteMS = int(avgFB)
	sum.P95FirstByteMS = int(p95FB)

	var rcSum int64
	_ = ss.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_micro), 0)
		 FROM ledger
		 WHERE kind IN ('recharge', 'redemption') AND created_at >= $1 AND created_at <= $2
		   AND ($3 = 0 OR customer_id = $3)`,
		f.From, f.To, f.CustomerID,
	).Scan(&rcSum)
	sum.TotalRechargeMicro = money.MicroYuan(rcSum)
	sum.TotalRechargeYuan = sum.TotalRechargeMicro.FormatYuan()
	out.Summary = sum

	// 2. Daily
	dRows, err := ss.db.QueryContext(ctx,
		`SELECT
			to_char(date_trunc('day', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
			COUNT(*),
			COUNT(*) FILTER (WHERE status = 'ok'),
			COUNT(*) FILTER (WHERE status <> 'ok'),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(actual_micro), 0)
		 FROM call_records
		 WHERE created_at >= $1 AND created_at <= $2
		   AND ($3 = 0 OR customer_id = $3)
		   AND ($4 = 0 OR group_id = $4)
		   AND ($5 = 0 OR channel_id = $5)
		   AND ($6 = 0 OR token_id = $6)
		   AND ($7 = '' OR model = $7)
		   AND ($8 = '' OR protocol = $8)
		 GROUP BY 1
		 ORDER BY 1 ASC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer dRows.Close()
	for dRows.Next() {
		var d ports.DailyStat
		var act int64
		if err := dRows.Scan(&d.Day, &d.TotalCalls, &d.OKCalls, &d.ErrorCalls, &d.InputTokens, &d.OutputTokens, &act); err != nil {
			return out, err
		}
		d.ActualMicro = money.MicroYuan(act)
		d.ActualYuan = d.ActualMicro.FormatYuan()
		out.Daily = append(out.Daily, d)
	}
	if err := dRows.Err(); err != nil {
		return out, err
	}

	// 3. By Model
	mRows, err := ss.db.QueryContext(ctx,
		`SELECT
			model,
			COUNT(*),
			COUNT(*) FILTER (WHERE status = 'ok'),
			COUNT(*) FILTER (WHERE status <> 'ok'),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(actual_micro), 0),
			COALESCE(AVG(first_byte_ms) FILTER (WHERE first_byte_ms > 0), 0)
		 FROM call_records
		 WHERE created_at >= $1 AND created_at <= $2
		   AND ($3 = 0 OR customer_id = $3)
		   AND ($4 = 0 OR group_id = $4)
		   AND ($5 = 0 OR channel_id = $5)
		   AND ($6 = 0 OR token_id = $6)
		   AND ($7 = '' OR model = $7)
		   AND ($8 = '' OR protocol = $8)
		 GROUP BY model
		 ORDER BY SUM(actual_micro) DESC, COUNT(*) DESC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer mRows.Close()
	for mRows.Next() {
		var m ports.ModelStat
		var act int64
		var avg float64
		if err := mRows.Scan(&m.Model, &m.TotalCalls, &m.OKCalls, &m.ErrorCalls, &m.InputTokens, &m.OutputTokens, &act, &avg); err != nil {
			return out, err
		}
		m.ActualMicro = money.MicroYuan(act)
		m.ActualYuan = m.ActualMicro.FormatYuan()
		m.AvgFirstByteMS = int(avg)
		out.ByModel = append(out.ByModel, m)
	}
	if err := mRows.Err(); err != nil {
		return out, err
	}

	// 4. By Token
	tRows, err := ss.db.QueryContext(ctx,
		`SELECT
			t.token_id, t.customer_id, c.name, t.name, t.prefix, t.revoked,
			COUNT(cr.request_id),
			COUNT(cr.request_id) FILTER (WHERE cr.status = 'ok'),
			COUNT(cr.request_id) FILTER (WHERE cr.status <> 'ok'),
			COALESCE(SUM(cr.input_tokens), 0),
			COALESCE(SUM(cr.output_tokens), 0),
			COALESCE(SUM(cr.actual_micro), 0),
			t.last_used_at
		 FROM tokens t
		 JOIN customers c ON c.customer_id = t.customer_id
		 LEFT JOIN call_records cr ON cr.token_id = t.token_id
		   AND cr.created_at >= $1 AND cr.created_at <= $2
		   AND ($4 = 0 OR cr.group_id = $4)
		   AND ($5 = 0 OR cr.channel_id = $5)
		   AND ($7 = '' OR cr.model = $7)
		   AND ($8 = '' OR cr.protocol = $8)
		 WHERE ($3 = 0 OR t.customer_id = $3)
		   AND ($6 = 0 OR t.token_id = $6)
		 GROUP BY t.token_id, t.customer_id, c.name, t.name, t.prefix, t.revoked, t.last_used_at
		 ORDER BY COALESCE(SUM(cr.actual_micro), 0) DESC, COUNT(cr.request_id) DESC, t.token_id DESC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer tRows.Close()
	for tRows.Next() {
		var ts ports.TokenStat
		var act int64
		var lu sql.NullTime
		if err := tRows.Scan(&ts.TokenID, &ts.CustomerID, &ts.CustomerName, &ts.TokenName, &ts.Prefix, &ts.Revoked,
			&ts.TotalCalls, &ts.OKCalls, &ts.ErrorCalls, &ts.InputTokens, &ts.OutputTokens, &act, &lu); err != nil {
			return out, err
		}
		if !includeAdminDimensions {
			ts.CustomerName = ""
		}
		ts.ActualMicro = money.MicroYuan(act)
		ts.ActualYuan = ts.ActualMicro.FormatYuan()
		if lu.Valid {
			v := lu.Time
			ts.LastUsedAt = &v
		}
		out.ByToken = append(out.ByToken, ts)
	}
	if err := tRows.Err(); err != nil {
		return out, err
	}

	// 5. By Protocol
	pRows, err := ss.db.QueryContext(ctx,
		`SELECT protocol, COUNT(*), COUNT(*) FILTER (WHERE status = 'ok'),
		        COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0), COALESCE(SUM(actual_micro), 0)
		 FROM call_records
		 WHERE created_at >= $1 AND created_at <= $2
		   AND ($3 = 0 OR customer_id = $3)
		   AND ($4 = 0 OR group_id = $4)
		   AND ($5 = 0 OR channel_id = $5)
		   AND ($6 = 0 OR token_id = $6)
		   AND ($7 = '' OR model = $7)
		   AND ($8 = '' OR protocol = $8)
		 GROUP BY protocol
		 ORDER BY COUNT(*) DESC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer pRows.Close()
	for pRows.Next() {
		var ps ports.ProtocolStat
		var act int64
		if err := pRows.Scan(&ps.Protocol, &ps.TotalCalls, &ps.OKCalls, &ps.InputTokens, &ps.OutputTokens, &act); err != nil {
			return out, err
		}
		ps.ActualMicro = money.MicroYuan(act)
		ps.ActualYuan = ps.ActualMicro.FormatYuan()
		out.ByProtocol = append(out.ByProtocol, ps)
	}
	if err := pRows.Err(); err != nil {
		return out, err
	}

	if !includeAdminDimensions {
		return out, nil
	}

	// 6. By Group (admin only)
	gRows, err := ss.db.QueryContext(ctx,
		`SELECT
			g.group_id, g.name,
			(SELECT COUNT(*) FROM customer_groups cg WHERE cg.group_id = g.group_id),
			COUNT(cr.request_id),
			COUNT(cr.request_id) FILTER (WHERE cr.status = 'ok'),
			COUNT(cr.request_id) FILTER (WHERE cr.status = 'disconnected'),
			COALESCE(SUM(cr.input_tokens), 0),
			COALESCE(SUM(cr.output_tokens), 0),
			COALESCE(SUM(cr.actual_micro), 0),
			COALESCE(AVG(cr.first_byte_ms) FILTER (WHERE cr.first_byte_ms > 0), 0)
		 FROM groups g
		 LEFT JOIN call_records cr ON cr.group_id = g.group_id
		   AND cr.created_at >= $1 AND cr.created_at <= $2
		   AND ($3 = 0 OR cr.customer_id = $3)
		   AND ($5 = 0 OR cr.channel_id = $5)
		   AND ($6 = 0 OR cr.token_id = $6)
		   AND ($7 = '' OR cr.model = $7)
		   AND ($8 = '' OR cr.protocol = $8)
		 WHERE ($4 = 0 OR g.group_id = $4)
		 GROUP BY g.group_id, g.name
		 ORDER BY COALESCE(SUM(cr.actual_micro), 0) DESC, g.group_id ASC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer gRows.Close()
	for gRows.Next() {
		var gs ports.GroupStat
		var act int64
		var avg float64
		if err := gRows.Scan(&gs.GroupID, &gs.GroupName, &gs.MemberCount, &gs.TotalCalls, &gs.OKCalls, &gs.Disconnected,
			&gs.InputTokens, &gs.OutputTokens, &act, &avg); err != nil {
			return out, err
		}
		gs.ActualMicro = money.MicroYuan(act)
		gs.ActualYuan = gs.ActualMicro.FormatYuan()
		gs.AvgFirstByteMS = int(avg)
		out.ByGroup = append(out.ByGroup, gs)
	}
	if err := gRows.Err(); err != nil {
		return out, err
	}

	// 7. By Customer (admin only)
	cRows, err := ss.db.QueryContext(ctx,
		`SELECT
			c.customer_id, c.name, c.status, c.balance_micro,
			COALESCE((SELECT ARRAY_AGG(cg.group_id ORDER BY cg.is_primary DESC, cg.group_id) FROM customer_groups cg WHERE cg.customer_id = c.customer_id), '{}'),
			(SELECT COUNT(*) FROM tokens tk WHERE tk.customer_id = c.customer_id),
			COUNT(cr.request_id),
			COUNT(cr.request_id) FILTER (WHERE cr.status = 'ok'),
			COUNT(cr.request_id) FILTER (WHERE cr.status <> 'ok'),
			COUNT(cr.request_id) FILTER (WHERE cr.status = 'disconnected'),
			COALESCE(SUM(cr.input_tokens), 0),
			COALESCE(SUM(cr.output_tokens), 0),
			COALESCE(SUM(cr.actual_micro), 0),
			MAX(cr.created_at)
		 FROM customers c
		 LEFT JOIN call_records cr ON cr.customer_id = c.customer_id
		   AND cr.created_at >= $1 AND cr.created_at <= $2
		   AND ($4 = 0 OR cr.group_id = $4)
		   AND ($5 = 0 OR cr.channel_id = $5)
		   AND ($6 = 0 OR cr.token_id = $6)
		   AND ($7 = '' OR cr.model = $7)
		   AND ($8 = '' OR cr.protocol = $8)
		 WHERE ($3 = 0 OR c.customer_id = $3)
		 GROUP BY c.customer_id, c.name, c.status, c.balance_micro
		 ORDER BY COALESCE(SUM(cr.actual_micro), 0) DESC, c.customer_id ASC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer cRows.Close()
	for cRows.Next() {
		var cs ports.CustomerStat
		var bal, act int64
		var gids pq.Int64Array
		var lastAt sql.NullTime
		if err := cRows.Scan(&cs.CustomerID, &cs.CustomerName, &cs.Status, &bal, &gids, &cs.TokenCount,
			&cs.TotalCalls, &cs.OKCalls, &cs.ErrorCalls, &cs.Disconnected,
			&cs.InputTokens, &cs.OutputTokens, &act, &lastAt); err != nil {
			return out, err
		}
		cs.BalanceMicro = money.MicroYuan(bal)
		cs.BalanceYuan = cs.BalanceMicro.FormatYuan()
		cs.GroupIDs = []int64(gids)
		cs.ActualMicro = money.MicroYuan(act)
		cs.ActualYuan = cs.ActualMicro.FormatYuan()
		if lastAt.Valid {
			v := lastAt.Time
			cs.LastCallAt = &v
		}
		out.ByCustomer = append(out.ByCustomer, cs)
	}
	if err := cRows.Err(); err != nil {
		return out, err
	}

	// 8. By Channel (admin only)
	chRows, err := ss.db.QueryContext(ctx,
		`SELECT
			ch.channel_id, ch.name, ch.protocol, ch.healthy,
			COUNT(cr.request_id),
			COUNT(cr.request_id) FILTER (WHERE cr.status = 'ok'),
			COUNT(cr.request_id) FILTER (WHERE cr.status <> 'ok'),
			COALESCE(SUM(cr.input_tokens), 0),
			COALESCE(SUM(cr.output_tokens), 0),
			COALESCE(SUM(cr.actual_micro), 0),
			COALESCE(AVG(cr.first_byte_ms) FILTER (WHERE cr.first_byte_ms > 0), 0)
		 FROM channels ch
		 LEFT JOIN call_records cr ON cr.channel_id = ch.channel_id
		   AND cr.created_at >= $1 AND cr.created_at <= $2
		   AND ($3 = 0 OR cr.customer_id = $3)
		   AND ($4 = 0 OR cr.group_id = $4)
		   AND ($6 = 0 OR cr.token_id = $6)
		   AND ($7 = '' OR cr.model = $7)
		   AND ($8 = '' OR cr.protocol = $8)
		 WHERE ($5 = 0 OR ch.channel_id = $5)
		 GROUP BY ch.channel_id, ch.name, ch.protocol, ch.healthy
		 ORDER BY COUNT(cr.request_id) DESC, ch.channel_id ASC`,
		f.From, f.To, f.CustomerID, f.GroupID, f.ChannelID, f.TokenID, f.Model, f.Protocol,
	)
	if err != nil {
		return out, err
	}
	defer chRows.Close()
	for chRows.Next() {
		var chs ports.ChannelStat
		var act int64
		var avg float64
		if err := chRows.Scan(&chs.ChannelID, &chs.ChannelName, &chs.Protocol, &chs.Healthy,
			&chs.TotalCalls, &chs.OKCalls, &chs.ErrorCalls,
			&chs.InputTokens, &chs.OutputTokens, &act, &avg); err != nil {
			return out, err
		}
		chs.ActualMicro = money.MicroYuan(act)
		chs.ActualYuan = chs.ActualMicro.FormatYuan()
		chs.AvgFirstByteMS = int(avg)
		out.ByChannel = append(out.ByChannel, chs)
	}
	return out, chRows.Err()
}

// ---------------------------------------------------------------------------
// CustomerRepository
// ---------------------------------------------------------------------------

func (s *Store) GetByID(ctx context.Context, id int64) (customer.Customer, error) {
	return s.getCustomer(ctx, `WHERE c.customer_id = $1`, id)
}

func (s *Store) GetByName(ctx context.Context, name string) (customer.Customer, error) {
	return s.getCustomer(ctx, `WHERE c.name = $1`, name)
}

func (s *Store) GetByLogin(ctx context.Context, identifier string) (customer.Customer, error) {
	return s.getCustomer(ctx, `WHERE c.name = $1 OR (c.email <> '' AND LOWER(c.email) = LOWER($1))`, strings.TrimSpace(identifier))
}

func (s *Store) GetByAffCode(ctx context.Context, code string) (customer.Customer, error) {
	return s.getCustomer(ctx, `WHERE c.aff_code = $1`, strings.TrimSpace(code))
}

func (s *Store) getCustomer(ctx context.Context, where string, arg any) (customer.Customer, error) {
	var c customer.Customer
	var role, status string
	var bal, affTot int64
	var gid, invID sql.NullInt64
	var affCode sql.NullString
	var gids pq.Int64Array
	err := s.db.QueryRowContext(ctx,
		`SELECT c.customer_id, c.name, c.email, c.password_hash, c.role, c.balance_micro, c.group_id, c.note, c.status,
		        c.token_version, c.sync_dirty, c.aff_code, c.inviter_id, c.aff_total_micro, c.invited_count,
		        c.created_at, c.updated_at,
		        COALESCE((SELECT ARRAY_AGG(cg.group_id ORDER BY cg.is_primary DESC, cg.group_id) FROM customer_groups cg WHERE cg.customer_id = c.customer_id), '{}')
		 FROM customers c `+where,
		arg,
	).Scan(&c.ID, &c.Name, &c.Email, &c.PasswordHash, &role, &bal, &gid, &c.Note, &status,
		&c.TokenVersion, &c.SyncDirty, &affCode, &invID, &affTot, &c.InvitedCount,
		&c.CreatedAt, &c.UpdatedAt, &gids)
	if errors.Is(err, sql.ErrNoRows) {
		return customer.Customer{}, shared.ErrNotFound
	}
	if err != nil {
		return customer.Customer{}, err
	}
	c.Role = customer.Role(role)
	c.Status = customer.Status(status)
	c.Balance = money.MicroYuan(bal)
	c.AffCode = affCode.String
	c.AffTotal = money.MicroYuan(affTot)
	if invID.Valid {
		v := invID.Int64
		c.InviterID = &v
	}
	c.GroupID = gid.Int64
	c.GroupIDs = []int64(gids)
	if c.GroupID > 0 && len(c.GroupIDs) == 0 {
		c.GroupIDs = []int64{c.GroupID}
	}
	return c, nil
}

func generateAffCode() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

func (s *Store) Create(ctx context.Context, c customer.Customer, initialGift money.MicroYuan) (customer.Customer, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return customer.Customer{}, err
	}
	defer tx.Rollback()

	if strings.TrimSpace(c.AffCode) == "" {
		c.AffCode = generateAffCode()
	}
	c.Email = strings.ToLower(strings.TrimSpace(c.Email))

	var gid sql.NullInt64
	if c.GroupID > 0 {
		gid = sql.NullInt64{Int64: c.GroupID, Valid: true}
	}
	var inv sql.NullInt64
	if c.InviterID != nil && *c.InviterID > 0 {
		inv = sql.NullInt64{Int64: *c.InviterID, Valid: true}
	}
	err = tx.QueryRowContext(ctx,
		`INSERT INTO customers(name, email, password_hash, role, balance_micro, group_id, note, status, token_version, sync_dirty, aff_code, inviter_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, FALSE, $10, $11)
		 RETURNING customer_id, created_at, updated_at`,
		c.Name, c.Email, c.PasswordHash, string(c.Role), initialGift.Int64(), gid, c.Note, string(c.Status), c.TokenVersion, c.AffCode, inv,
	).Scan(&c.ID, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && strings.Contains(pqErr.Constraint, "email") {
				return customer.Customer{}, shared.NewSafeError(shared.ErrConflict, "邮箱已被注册")
			}
			return customer.Customer{}, shared.NewSafeError(shared.ErrConflict, "用户名已存在")
		}
		return customer.Customer{}, err
	}
	c.Balance = initialGift
	if initialGift > 0 {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO ledger(customer_id, kind, amount_micro, balance_after_micro, is_estimated, note)
			 VALUES ($1, 'gift', $2, $2, FALSE, '注册初始赠送')`,
			c.ID, initialGift.Int64(),
		)
		if err != nil {
			return customer.Customer{}, err
		}
	}
	if inv.Valid {
		_, _ = tx.ExecContext(ctx,
			`UPDATE customers SET invited_count = invited_count + 1, updated_at = now() WHERE customer_id = $1`,
			inv.Int64,
		)
	}
	if err := tx.Commit(); err != nil {
		return customer.Customer{}, err
	}
	return c, nil
}

func (s *Store) List(ctx context.Context) ([]customer.Customer, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.customer_id, c.name, c.email, c.password_hash, c.role, c.balance_micro, c.group_id, c.note, c.status,
		        c.token_version, c.sync_dirty, c.aff_code, c.inviter_id, c.aff_total_micro, c.invited_count,
		        c.created_at, c.updated_at,
		        COALESCE((SELECT ARRAY_AGG(cg.group_id ORDER BY cg.is_primary DESC, cg.group_id) FROM customer_groups cg WHERE cg.customer_id = c.customer_id), '{}')
		 FROM customers c ORDER BY c.customer_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanCustomers(rows)
}

func (s *Store) ListInvited(ctx context.Context, inviterID int64, limit int) ([]customer.Customer, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.customer_id, c.name, c.email, c.password_hash, c.role, c.balance_micro, c.group_id, c.note, c.status,
		        c.token_version, c.sync_dirty, c.aff_code, c.inviter_id, c.aff_total_micro, c.invited_count,
		        c.created_at, c.updated_at,
		        COALESCE((SELECT ARRAY_AGG(cg.group_id ORDER BY cg.is_primary DESC, cg.group_id) FROM customer_groups cg WHERE cg.customer_id = c.customer_id), '{}')
		 FROM customers c WHERE c.inviter_id = $1 ORDER BY c.customer_id DESC LIMIT $2`, inviterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanCustomers(rows)
}

func (s *Store) scanCustomers(rows *sql.Rows) ([]customer.Customer, error) {
	var out []customer.Customer
	for rows.Next() {
		var c customer.Customer
		var role, status string
		var bal, affTot int64
		var gid, invID sql.NullInt64
		var affCode sql.NullString
		var gids pq.Int64Array
		if err := rows.Scan(&c.ID, &c.Name, &c.Email, &c.PasswordHash, &role, &bal, &gid, &c.Note, &status,
			&c.TokenVersion, &c.SyncDirty, &affCode, &invID, &affTot, &c.InvitedCount,
			&c.CreatedAt, &c.UpdatedAt, &gids); err != nil {
			return nil, err
		}
		c.Role = customer.Role(role)
		c.Status = customer.Status(status)
		c.Balance = money.MicroYuan(bal)
		c.AffCode = affCode.String
		c.AffTotal = money.MicroYuan(affTot)
		if invID.Valid {
			v := invID.Int64
			c.InviterID = &v
		}
		c.GroupID = gid.Int64
		c.GroupIDs = []int64(gids)
		if c.GroupID > 0 && len(c.GroupIDs) == 0 {
			c.GroupIDs = []int64{c.GroupID}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpdateStatus(ctx context.Context, id int64, status customer.Status, bumpVersion bool) error {
	var res sql.Result
	var err error
	if bumpVersion {
		res, err = s.db.ExecContext(ctx,
			`UPDATE customers SET status = $1, token_version = token_version + 1, updated_at = now() WHERE customer_id = $2`,
			string(status), id)
	} else {
		res, err = s.db.ExecContext(ctx,
			`UPDATE customers SET status = $1, updated_at = now() WHERE customer_id = $2`,
			string(status), id)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	return nil
}

func (s *Store) UpdatePasswordHash(ctx context.Context, id int64, passwordHash string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE customers SET password_hash = $1, token_version = token_version + 1, updated_at = now() WHERE customer_id = $2`,
		passwordHash, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	return nil
}

func (s *Store) UpdateNote(ctx context.Context, id int64, note string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE customers SET note = $1, updated_at = now() WHERE customer_id = $2`, note, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	return nil
}

func (s *Store) UpdateProfile(ctx context.Context, id int64, note, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	res, err := s.db.ExecContext(ctx,
		`UPDATE customers SET note = $1, email = $2, updated_at = now() WHERE customer_id = $3`, note, email, id)
	if err != nil {
		if isUniqueViolation(err) {
			return shared.NewSafeError(shared.ErrConflict, "邮箱已被其他账号占用")
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	return nil
}

func (s *Store) GrantAffReward(ctx context.Context, inviterID int64, amount money.MicroYuan, note string, fromCustomerID int64) (money.MicroYuan, error) {
	if amount <= 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var curBal int64
	var curStatus string
	err = tx.QueryRowContext(ctx,
		`SELECT balance_micro, status FROM customers WHERE customer_id = $1 FOR UPDATE`, inviterID,
	).Scan(&curBal, &curStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, shared.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	nextBal := curBal + amount.Int64()
	nextStatus := curStatus
	if curStatus != string(customer.StatusFrozen) && nextBal >= 0 {
		nextStatus = string(customer.StatusActive)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE customers SET balance_micro = $1, status = $2, aff_total_micro = aff_total_micro + $3, updated_at = now() WHERE customer_id = $4`,
		nextBal, nextStatus, amount.Int64(), inviterID,
	); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ledger(customer_id, kind, amount_micro, balance_after_micro, is_estimated, note, operator_id)
		 VALUES ($1, 'aff_reward', $2, $3, FALSE, $4, $5)`,
		inviterID, amount.Int64(), nextBal, note, fromCustomerID,
	); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return money.MicroYuan(nextBal), nil
}

func (s *Store) CountRegisterGiftsByIPSince(ctx context.Context, ip string, since time.Time) (int, error) {
	ipAddr := nullableIP(ip)
	if !ipAddr.Valid {
		return 0, nil
	}
	var cnt int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_logs
		 WHERE action = 'customer.register'
		   AND client_ip = $1::inet
		   AND created_at >= $2
		   AND COALESCE((detail_json->>'gift_micro')::bigint, 0) > 0`,
		ipAddr.String, since,
	).Scan(&cnt)
	return cnt, err
}

func (s *Store) UpdateGroup(ctx context.Context, id int64, groupID int64) error {
	var gid sql.NullInt64
	if groupID > 0 {
		gid = sql.NullInt64{Int64: groupID, Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE customers SET group_id = $1, token_version = token_version + 1, updated_at = now() WHERE customer_id = $2`, gid, id)
	return err
}

func (s *Store) SetCustomerGroups(ctx context.Context, customerID int64, groupIDs []int64, primaryGroupID int64, assignedBy int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM customer_groups WHERE customer_id = $1`, customerID); err != nil {
		return err
	}
	var ab sql.NullInt64
	if assignedBy > 0 {
		ab = sql.NullInt64{Int64: assignedBy, Valid: true}
	}
	for _, gid := range groupIDs {
		isPrimary := gid == primaryGroupID
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO customer_groups(customer_id, group_id, is_primary, assigned_by) VALUES ($1, $2, $3, $4)`,
			customerID, gid, isPrimary, ab); err != nil {
			return err
		}
	}
	var pNull sql.NullInt64
	if primaryGroupID > 0 {
		pNull = sql.NullInt64{Int64: primaryGroupID, Valid: true}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE customers SET group_id = $1, token_version = token_version + 1, updated_at = now() WHERE customer_id = $2`,
		pNull, customerID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ListCustomerIDsByGroup(ctx context.Context, groupID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT customer_id FROM customer_groups WHERE group_id = $1 ORDER BY customer_id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) SetGroupMembers(ctx context.Context, groupID int64, customerIDs []int64, assignedBy int64) ([]int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 查找原成员以便计算全部受影响客户
	oldRows, err := tx.QueryContext(ctx, `SELECT customer_id FROM customer_groups WHERE group_id = $1`, groupID)
	if err != nil {
		return nil, err
	}
	affectedMap := make(map[int64]bool)
	for oldRows.Next() {
		var id int64
		if err := oldRows.Scan(&id); err != nil {
			oldRows.Close()
			return nil, err
		}
		affectedMap[id] = true
	}
	oldRows.Close()

	if _, err := tx.ExecContext(ctx, `DELETE FROM customer_groups WHERE group_id = $1`, groupID); err != nil {
		return nil, err
	}
	var ab sql.NullInt64
	if assignedBy > 0 {
		ab = sql.NullInt64{Int64: assignedBy, Valid: true}
	}
	for _, cid := range customerIDs {
		affectedMap[cid] = true
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO customer_groups(customer_id, group_id, is_primary, assigned_by)
			 VALUES ($1, $2, FALSE, $3)
			 ON CONFLICT (customer_id, group_id) DO NOTHING`,
			cid, groupID, ab); err != nil {
			return nil, err
		}
	}

	affected := make([]int64, 0, len(affectedMap))
	for cid := range affectedMap {
		affected = append(affected, cid)
		// 同步 customers.group_id（若原主分组已被移出，则切换至当前第一个所属分组或 NULL）
		if _, err := tx.ExecContext(ctx,
			`UPDATE customers c
			 SET group_id = COALESCE(
				(SELECT cg.group_id FROM customer_groups cg WHERE cg.customer_id = c.customer_id ORDER BY cg.is_primary DESC, cg.group_id ASC LIMIT 1),
				NULL
			 ),
			 token_version = token_version + 1,
			 updated_at = now()
			 WHERE c.customer_id = $1`, cid); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return affected, nil
}

func (s *Store) SetSyncDirty(ctx context.Context, id int64, dirty bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE customers SET sync_dirty = $1, updated_at = now() WHERE customer_id = $2`, dirty, id)
	return err
}

// ---------------------------------------------------------------------------
// TokenRepository
// ---------------------------------------------------------------------------

type TokenStore struct{ db *sql.DB }

func (s *Store) Tokens() *TokenStore { return &TokenStore{db: s.db} }

func (ts *TokenStore) GetByPrefix(ctx context.Context, prefix string) (token.Token, error) {
	return ts.getOne(ctx, `WHERE prefix = $1`, prefix)
}

func (ts *TokenStore) GetByID(ctx context.Context, id int64) (token.Token, error) {
	return ts.getOne(ctx, `WHERE token_id = $1`, id)
}

func (ts *TokenStore) getOne(ctx context.Context, where string, arg any) (token.Token, error) {
	var t token.Token
	var revAt, lastAt, expAt sql.NullTime
	var usedMicro int64
	var modelsB, ipsB []byte
	err := ts.db.QueryRowContext(ctx,
		`SELECT token_id, customer_id, name, prefix, hash, enabled, concurrency_max, arrears_limit_micro,
		        quota_limit_micro, used_micro, expired_at, models_json, allow_ips_json,
		        revoked, revoked_at, last_used_at, created_at
		 FROM tokens `+where,
		arg,
	).Scan(&t.ID, &t.CustomerID, &t.Name, &t.Prefix, &t.Hash, &t.Enabled, &t.ConcurrencyMax, &t.ArrearsLimitMicro,
		&t.QuotaLimitMicro, &usedMicro, &expAt, &modelsB, &ipsB,
		&t.Revoked, &revAt, &lastAt, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return token.Token{}, shared.ErrNotFound
	}
	if err != nil {
		return token.Token{}, err
	}
	t.UsedMicro = money.MicroYuan(usedMicro)
	if expAt.Valid {
		v := expAt.Time
		t.ExpiredAt = &v
	}
	if len(modelsB) > 0 {
		_ = json.Unmarshal(modelsB, &t.Models)
	}
	if len(ipsB) > 0 {
		_ = json.Unmarshal(ipsB, &t.AllowIPs)
	}
	if revAt.Valid {
		v := revAt.Time
		t.RevokedAt = &v
	}
	if lastAt.Valid {
		v := lastAt.Time
		t.LastUsedAt = &v
	}
	gids, err := ts.loadGroupIDs(ctx, t.ID)
	if err != nil {
		return token.Token{}, err
	}
	t.GroupIDs = gids
	return t, nil
}

func (ts *TokenStore) loadGroupIDs(ctx context.Context, tokenID int64) ([]int64, error) {
	rows, err := ts.db.QueryContext(ctx, `SELECT group_id FROM token_groups WHERE token_id = $1 ORDER BY group_id`, tokenID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (ts *TokenStore) ListByCustomer(ctx context.Context, customerID int64) ([]token.Token, error) {
	rows, err := ts.db.QueryContext(ctx,
		`SELECT token_id, customer_id, name, prefix, hash, enabled, concurrency_max, arrears_limit_micro,
		        quota_limit_micro, used_micro, expired_at, models_json, allow_ips_json,
		        revoked, revoked_at, last_used_at, created_at
		 FROM tokens WHERE customer_id = $1 ORDER BY token_id DESC`, customerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []token.Token
	for rows.Next() {
		var t token.Token
		var revAt, lastAt, expAt sql.NullTime
		var usedMicro int64
		var modelsB, ipsB []byte
		if err := rows.Scan(&t.ID, &t.CustomerID, &t.Name, &t.Prefix, &t.Hash, &t.Enabled, &t.ConcurrencyMax, &t.ArrearsLimitMicro,
			&t.QuotaLimitMicro, &usedMicro, &expAt, &modelsB, &ipsB,
			&t.Revoked, &revAt, &lastAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		t.UsedMicro = money.MicroYuan(usedMicro)
		if expAt.Valid {
			v := expAt.Time
			t.ExpiredAt = &v
		}
		if len(modelsB) > 0 {
			_ = json.Unmarshal(modelsB, &t.Models)
		}
		if len(ipsB) > 0 {
			_ = json.Unmarshal(ipsB, &t.AllowIPs)
		}
		if revAt.Valid {
			v := revAt.Time
			t.RevokedAt = &v
		}
		if lastAt.Valid {
			v := lastAt.Time
			t.LastUsedAt = &v
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		gids, err := ts.loadGroupIDs(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].GroupIDs = gids
	}
	return out, nil
}

func marshalStringSliceJSON(s []string) string {
	if len(s) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func (ts *TokenStore) Create(ctx context.Context, t token.Token) (token.Token, error) {
	tx, err := ts.db.BeginTx(ctx, nil)
	if err != nil {
		return token.Token{}, err
	}
	defer tx.Rollback()
	if !t.Enabled {
		// 默认新建令牌启用（除非显式禁用）
	}
	var exp sql.NullTime
	if t.ExpiredAt != nil {
		exp = sql.NullTime{Time: *t.ExpiredAt, Valid: true}
	}
	err = tx.QueryRowContext(ctx,
		`INSERT INTO tokens(customer_id, name, prefix, hash, enabled, concurrency_max, arrears_limit_micro, quota_limit_micro, expired_at, models_json, allow_ips_json, revoked)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, FALSE)
		 RETURNING token_id, created_at`,
		t.CustomerID, t.Name, t.Prefix, t.Hash, t.Enabled, t.ConcurrencyMax, t.ArrearsLimitMicro, t.QuotaLimitMicro, exp, marshalStringSliceJSON(t.Models), marshalStringSliceJSON(t.AllowIPs),
	).Scan(&t.ID, &t.CreatedAt)
	if err != nil {
		return token.Token{}, err
	}
	for _, gid := range t.GroupIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO token_groups(token_id, group_id) VALUES ($1, $2)`, t.ID, gid); err != nil {
			return token.Token{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return token.Token{}, err
	}
	return t, nil
}

func (ts *TokenStore) Update(ctx context.Context, t token.Token) error {
	tx, err := ts.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exp sql.NullTime
	if t.ExpiredAt != nil {
		exp = sql.NullTime{Time: *t.ExpiredAt, Valid: true}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE tokens
		 SET name = $1, enabled = $2, concurrency_max = $3, arrears_limit_micro = $4,
		     quota_limit_micro = $5, expired_at = $6, models_json = $7, allow_ips_json = $8
		 WHERE token_id = $9`,
		t.Name, t.Enabled, t.ConcurrencyMax, t.ArrearsLimitMicro,
		t.QuotaLimitMicro, exp, marshalStringSliceJSON(t.Models), marshalStringSliceJSON(t.AllowIPs), t.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM token_groups WHERE token_id = $1`, t.ID); err != nil {
		return err
	}
	for _, gid := range t.GroupIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO token_groups(token_id, group_id) VALUES ($1, $2)`, t.ID, gid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (ts *TokenStore) Revoke(ctx context.Context, id int64) (string, int64, error) {
	var prefix string
	var cid int64
	err := ts.db.QueryRowContext(ctx,
		`UPDATE tokens SET revoked = TRUE, revoked_at = COALESCE(revoked_at, now())
		 WHERE token_id = $1
		 RETURNING prefix, customer_id`, id).Scan(&prefix, &cid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, shared.ErrNotFound
	}
	return prefix, cid, err
}

func (ts *TokenStore) TouchLastUsed(ctx context.Context, id int64, at time.Time) error {
	_, err := ts.db.ExecContext(ctx, `UPDATE tokens SET last_used_at = $1 WHERE token_id = $2`, at, id)
	return err
}

// ---------------------------------------------------------------------------
// GroupRepository
// ---------------------------------------------------------------------------

type GroupStore struct{ db *sql.DB }

func (s *Store) Groups() *GroupStore { return &GroupStore{db: s.db} }

func (gs *GroupStore) GetByID(ctx context.Context, id int64) (group.Group, error) {
	var g group.Group
	err := gs.db.QueryRowContext(ctx,
		`SELECT group_id, name, description, is_public, price_ratio_permille, concurrency_max, arrears_limit_micro, default_max_tokens, created_at, updated_at
		 FROM groups WHERE group_id = $1`, id).
		Scan(&g.ID, &g.Name, &g.Description, &g.IsPublic, &g.PriceRatioPermille, &g.ConcurrencyMax, &g.ArrearsLimitMicro, &g.DefaultMaxTokens, &g.CreatedAt, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return group.Group{}, shared.ErrNotFound
	}
	if err != nil {
		return group.Group{}, err
	}
	if err := gs.hydrate(ctx, &g); err != nil {
		return group.Group{}, err
	}
	return g, nil
}

func (gs *GroupStore) List(ctx context.Context) ([]group.Group, error) {
	rows, err := gs.db.QueryContext(ctx,
		`SELECT group_id, name, description, is_public, price_ratio_permille, concurrency_max, arrears_limit_micro, default_max_tokens, created_at, updated_at
		 FROM groups ORDER BY group_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return gs.scanMany(ctx, rows)
}

func (gs *GroupStore) ListByIDs(ctx context.Context, ids []int64) ([]group.Group, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := gs.db.QueryContext(ctx,
		`SELECT group_id, name, description, is_public, price_ratio_permille, concurrency_max, arrears_limit_micro, default_max_tokens, created_at, updated_at
		 FROM groups WHERE group_id = ANY($1) ORDER BY group_id ASC`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return gs.scanMany(ctx, rows)
}

func (gs *GroupStore) scanMany(ctx context.Context, rows *sql.Rows) ([]group.Group, error) {
	var out []group.Group
	for rows.Next() {
		var g group.Group
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.IsPublic, &g.PriceRatioPermille, &g.ConcurrencyMax, &g.ArrearsLimitMicro, &g.DefaultMaxTokens, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := gs.hydrate(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (gs *GroupStore) hydrate(ctx context.Context, g *group.Group) error {
	mRows, err := gs.db.QueryContext(ctx,
		`SELECT model_id, input_micro_per_million, output_micro_per_million
		 FROM group_models WHERE group_id = $1 ORDER BY model_id`, g.ID)
	if err != nil {
		return err
	}
	defer mRows.Close()
	for mRows.Next() {
		var m group.ModelRate
		if err := mRows.Scan(&m.ModelID, &m.InputMicroPerMillion, &m.OutputMicroPerMillion); err != nil {
			return err
		}
		g.Models = append(g.Models, m)
	}
	if err := mRows.Err(); err != nil {
		return err
	}
	cRows, err := gs.db.QueryContext(ctx, `SELECT channel_id FROM group_channels WHERE group_id = $1 ORDER BY channel_id`, g.ID)
	if err != nil {
		return err
	}
	defer cRows.Close()
	for cRows.Next() {
		var id int64
		if err := cRows.Scan(&id); err != nil {
			return err
		}
		g.ChannelIDs = append(g.ChannelIDs, id)
	}
	return cRows.Err()
}

func (gs *GroupStore) Create(ctx context.Context, g group.Group) (group.Group, error) {
	err := gs.db.QueryRowContext(ctx,
		`INSERT INTO groups(name, description, is_public, price_ratio_permille, concurrency_max, arrears_limit_micro, default_max_tokens)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 RETURNING group_id, created_at, updated_at`,
		g.Name, g.Description, g.IsPublic, g.PriceRatioPermille, g.ConcurrencyMax, g.ArrearsLimitMicro, g.DefaultMaxTokens,
	).Scan(&g.ID, &g.CreatedAt, &g.UpdatedAt)
	if isUniqueViolation(err) {
		return group.Group{}, shared.NewSafeError(shared.ErrConflict, "分组名已存在")
	}
	return g, err
}

func (gs *GroupStore) Update(ctx context.Context, g group.Group) error {
	res, err := gs.db.ExecContext(ctx,
		`UPDATE groups SET name = COALESCE(NULLIF($1,''), name), description = $2, is_public = $3, price_ratio_permille = $4, concurrency_max = $5, arrears_limit_micro = $6, default_max_tokens = $7, updated_at = now()
		 WHERE group_id = $8`,
		g.Name, g.Description, g.IsPublic, g.PriceRatioPermille, g.ConcurrencyMax, g.ArrearsLimitMicro, g.DefaultMaxTokens, g.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	return nil
}

func (gs *GroupStore) ReplaceModels(ctx context.Context, groupID int64, models []group.ModelRate) error {
	tx, err := gs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_models WHERE group_id = $1`, groupID); err != nil {
		return err
	}
	for _, m := range models {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO group_models(group_id, model_id, input_micro_per_million, output_micro_per_million)
			 VALUES ($1, $2, $3, $4)`,
			groupID, m.ModelID, m.InputMicroPerMillion, m.OutputMicroPerMillion); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (gs *GroupStore) ReplaceChannels(ctx context.Context, groupID int64, channelIDs []int64) error {
	tx, err := gs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_channels WHERE group_id = $1`, groupID); err != nil {
		return err
	}
	for _, cid := range channelIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO group_channels(group_id, channel_id) VALUES ($1, $2)`, groupID, cid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// ChannelRepository
// ---------------------------------------------------------------------------

type ChannelStore struct{ db *sql.DB }

func (s *Store) Channels() *ChannelStore { return &ChannelStore{db: s.db} }

func (cs *ChannelStore) GetByID(ctx context.Context, id int64) (channel.Channel, error) {
	var ch channel.Channel
	var proto string
	var cd sql.NullTime
	var mapJSON []byte
	err := cs.db.QueryRowContext(ctx,
		`SELECT channel_id, name, protocol, base_url, encrypted_key, key_version, supports_usage, healthy, priority, weight, model_mapping, consecutive_failures, cooldown_until, created_at, updated_at
		 FROM channels WHERE channel_id = $1`, id).
		Scan(&ch.ID, &ch.Name, &proto, &ch.BaseURL, &ch.EncryptedKey, &ch.KeyVersion, &ch.SupportsUsage, &ch.Healthy, &ch.Priority, &ch.Weight, &mapJSON, &ch.ConsecutiveFailures, &cd, &ch.CreatedAt, &ch.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return channel.Channel{}, shared.ErrNotFound
	}
	if err != nil {
		return channel.Channel{}, err
	}
	ch.Protocol = channel.Protocol(proto)
	if len(mapJSON) > 0 {
		_ = json.Unmarshal(mapJSON, &ch.ModelMapping)
	}
	if cd.Valid {
		t := cd.Time
		ch.CooldownUntil = &t
	}
	models, err := cs.loadModels(ctx, ch.ID)
	if err != nil {
		return channel.Channel{}, err
	}
	ch.Models = models
	return ch, nil
}

func (cs *ChannelStore) List(ctx context.Context) ([]channel.Channel, error) {
	rows, err := cs.db.QueryContext(ctx,
		`SELECT channel_id, name, protocol, base_url, encrypted_key, key_version, supports_usage, healthy, priority, weight, model_mapping, consecutive_failures, cooldown_until, created_at, updated_at
		 FROM channels ORDER BY priority ASC, channel_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return cs.scanMany(ctx, rows)
}

func (cs *ChannelStore) ListByIDs(ctx context.Context, ids []int64) ([]channel.Channel, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := cs.db.QueryContext(ctx,
		`SELECT channel_id, name, protocol, base_url, encrypted_key, key_version, supports_usage, healthy, priority, weight, model_mapping, consecutive_failures, cooldown_until, created_at, updated_at
		 FROM channels WHERE channel_id = ANY($1) ORDER BY priority ASC, channel_id ASC`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return cs.scanMany(ctx, rows)
}

func (cs *ChannelStore) scanMany(ctx context.Context, rows *sql.Rows) ([]channel.Channel, error) {
	var out []channel.Channel
	for rows.Next() {
		var ch channel.Channel
		var proto string
		var cd sql.NullTime
		var mapJSON []byte
		if err := rows.Scan(&ch.ID, &ch.Name, &proto, &ch.BaseURL, &ch.EncryptedKey, &ch.KeyVersion, &ch.SupportsUsage, &ch.Healthy, &ch.Priority, &ch.Weight, &mapJSON, &ch.ConsecutiveFailures, &cd, &ch.CreatedAt, &ch.UpdatedAt); err != nil {
			return nil, err
		}
		ch.Protocol = channel.Protocol(proto)
		if len(mapJSON) > 0 {
			_ = json.Unmarshal(mapJSON, &ch.ModelMapping)
		}
		if cd.Valid {
			t := cd.Time
			ch.CooldownUntil = &t
		}
		out = append(out, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		ms, err := cs.loadModels(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].Models = ms
	}
	return out, nil
}

func (cs *ChannelStore) loadModels(ctx context.Context, chID int64) ([]string, error) {
	rows, err := cs.db.QueryContext(ctx, `SELECT model_id FROM channel_models WHERE channel_id = $1 ORDER BY model_id`, chID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (cs *ChannelStore) ListGroupsForChannel(ctx context.Context, channelID int64) ([]int64, error) {
	rows, err := cs.db.QueryContext(ctx, `SELECT group_id FROM group_channels WHERE channel_id = $1 ORDER BY group_id`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (cs *ChannelStore) Create(ctx context.Context, ch channel.Channel) (channel.Channel, error) {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return channel.Channel{}, err
	}
	defer tx.Rollback()
	if ch.Weight <= 0 {
		ch.Weight = 10
	}
	mapB := []byte("{}")
	if len(ch.ModelMapping) > 0 {
		mapB, _ = json.Marshal(ch.ModelMapping)
	}
	err = tx.QueryRowContext(ctx,
		`INSERT INTO channels(name, protocol, base_url, encrypted_key, key_version, supports_usage, healthy, priority, weight, model_mapping)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING channel_id, created_at, updated_at`,
		ch.Name, string(ch.Protocol), ch.BaseURL, ch.EncryptedKey, ch.KeyVersion, ch.SupportsUsage, ch.Healthy, ch.Priority, ch.Weight, string(mapB),
	).Scan(&ch.ID, &ch.CreatedAt, &ch.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return channel.Channel{}, shared.NewSafeError(shared.ErrConflict, "渠道名已存在")
		}
		return channel.Channel{}, err
	}
	for _, m := range ch.Models {
		if _, err := tx.ExecContext(ctx, `INSERT INTO channel_models(channel_id, model_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, ch.ID, m); err != nil {
			return channel.Channel{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return channel.Channel{}, err
	}
	return ch, nil
}

func (cs *ChannelStore) Update(ctx context.Context, ch channel.Channel) error {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w := ch.Weight
	if w <= 0 {
		w = 10
	}
	mapB := []byte("{}")
	if len(ch.ModelMapping) > 0 {
		mapB, _ = json.Marshal(ch.ModelMapping)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE channels SET name = $1, base_url = $2, supports_usage = $3, priority = $4, weight = $5, model_mapping = $6, updated_at = now()
		 WHERE channel_id = $7`,
		ch.Name, ch.BaseURL, ch.SupportsUsage, ch.Priority, w, string(mapB), ch.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	if ch.Models != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM channel_models WHERE channel_id = $1`, ch.ID); err != nil {
			return err
		}
		for _, m := range ch.Models {
			if _, err := tx.ExecContext(ctx, `INSERT INTO channel_models(channel_id, model_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, ch.ID, m); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (cs *ChannelStore) UpdateEncryptedKey(ctx context.Context, id int64, keyVersion int, encryptedKey []byte) error {
	res, err := cs.db.ExecContext(ctx,
		`UPDATE channels SET key_version = $1, encrypted_key = $2, updated_at = now() WHERE channel_id = $3`,
		keyVersion, encryptedKey, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.ErrNotFound
	}
	return nil
}

func (cs *ChannelStore) UpdateHealth(ctx context.Context, id int64, healthy bool, consecutiveFailures int, cooldownUntil *time.Time) error {
	var cd sql.NullTime
	if cooldownUntil != nil {
		cd = sql.NullTime{Time: *cooldownUntil, Valid: true}
	}
	_, err := cs.db.ExecContext(ctx,
		`UPDATE channels SET healthy = $1, consecutive_failures = $2, cooldown_until = $3, updated_at = now() WHERE channel_id = $4`,
		healthy, consecutiveFailures, cd, id)
	return err
}

func (cs *ChannelStore) ListAllEncryptedKeys(ctx context.Context) ([]ports.ChannelSecretRow, error) {
	rows, err := cs.db.QueryContext(ctx, `SELECT channel_id, key_version, encrypted_key FROM channels ORDER BY channel_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.ChannelSecretRow
	for rows.Next() {
		var r ports.ChannelSecretRow
		if err := rows.Scan(&r.ChannelID, &r.KeyVersion, &r.EncryptedKey); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (cs *ChannelStore) BatchUpdateEncryptedKeys(ctx context.Context, rows []ports.ChannelSecretRow) error {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx,
			`UPDATE channels SET key_version = $1, encrypted_key = $2, updated_at = now() WHERE channel_id = $3`,
			r.KeyVersion, r.EncryptedKey, r.ChannelID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// ResponseRouteRepository (B1)
// ---------------------------------------------------------------------------

type ResponseRouteStore struct{ db *sql.DB }

func (s *Store) ResponseRoutes() *ResponseRouteStore { return &ResponseRouteStore{db: s.db} }

func (rs *ResponseRouteStore) Save(ctx context.Context, route ports.ResponseRoute) error {
	_, err := rs.db.ExecContext(ctx,
		`INSERT INTO response_routes(response_id, customer_id, group_id, channel_id)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (response_id) DO NOTHING`,
		route.ResponseID, route.CustomerID, route.GroupID, route.ChannelID)
	return err
}

func (rs *ResponseRouteStore) Lookup(ctx context.Context, responseID string) (ports.ResponseRoute, error) {
	var r ports.ResponseRoute
	err := rs.db.QueryRowContext(ctx,
		`SELECT response_id, customer_id, group_id, channel_id, created_at
		 FROM response_routes WHERE response_id = $1`, responseID).
		Scan(&r.ResponseID, &r.CustomerID, &r.GroupID, &r.ChannelID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ResponseRoute{}, shared.ErrNotFound
	}
	return r, err
}

// ---------------------------------------------------------------------------
// AuditRepository
// ---------------------------------------------------------------------------

type AuditStore struct{ db *sql.DB }

func (s *Store) Audit() *AuditStore { return &AuditStore{db: s.db} }

func (as *AuditStore) Append(ctx context.Context, e ports.AuditEntry) error {
	var actor sql.NullInt64
	if e.ActorID > 0 {
		actor = sql.NullInt64{Int64: e.ActorID, Valid: true}
	}
	ip := nullableIP(e.ClientIP)
	var rid sql.NullString
	if e.RequestID != "" {
		rid = sql.NullString{String: e.RequestID, Valid: true}
	}
	detail := e.DetailJSON
	if detail == "" {
		detail = "{}"
	}
	_, err := as.db.ExecContext(ctx,
		`INSERT INTO audit_logs(actor_id, actor_role, action, target_type, target_id, detail_json, client_ip, request_id)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8)`,
		actor, e.ActorRole, e.Action, e.TargetType, e.TargetID, detail, ip, rid)
	return err
}

func (as *AuditStore) List(ctx context.Context, limit, offset int) ([]ports.AuditEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := as.db.QueryContext(ctx,
		`SELECT audit_id, COALESCE(actor_id, 0), actor_role, action, target_type, target_id, detail_json::text, COALESCE(host(client_ip), ''), COALESCE(request_id, ''), created_at
		 FROM audit_logs ORDER BY audit_id DESC LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.AuditEntry
	for rows.Next() {
		var e ports.AuditEntry
		if err := rows.Scan(&e.ID, &e.ActorID, &e.ActorRole, &e.Action, &e.TargetType, &e.TargetID, &e.DetailJSON, &e.ClientIP, &e.RequestID, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
