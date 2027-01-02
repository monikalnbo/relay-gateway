package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	goredis "github.com/redis/go-redis/v9"
)

const defaultLeaseTTLSeconds = 900

// Client Redis 实时准入/扣减/缓存实现（纯整数微元，Lua 原子执行 + 租约自愈）。
type Client struct {
	rdb           *goredis.Client
	admissionLua  *goredis.Script
	deductLua     *goredis.Script
	releaseLua    *goredis.Script
	settledTTLSec int
	leaseTTLSec   int
}

// New 连接 Redis 并加载 Lua 脚本。
func New(ctx context.Context, addr, password string, db, settledTTLSec int, scriptsDir string) (*Client, error) {
	if addr == "" {
		return nil, fmt.Errorf("redis: empty addr")
	}
	if settledTTLSec <= 0 {
		settledTTLSec = 86400
	}
	rdb := goredis.NewClient(&goredis.Options{
		Addr:     addr,
		Password: password,
		DB:       db,
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	admSrc, err := os.ReadFile(filepath.Join(scriptsDir, "admission.lua"))
	if err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("load admission.lua: %w", err)
	}
	dedSrc, err := os.ReadFile(filepath.Join(scriptsDir, "deduct.lua"))
	if err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("load deduct.lua: %w", err)
	}
	relSrc, err := os.ReadFile(filepath.Join(scriptsDir, "release.lua"))
	if err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("load release.lua: %w", err)
	}
	return &Client{
		rdb:           rdb,
		admissionLua:  goredis.NewScript(string(admSrc)),
		deductLua:     goredis.NewScript(string(dedSrc)),
		releaseLua:    goredis.NewScript(string(relSrc)),
		settledTTLSec: settledTTLSec,
		leaseTTLSec:   defaultLeaseTTLSeconds,
	}, nil
}

func (c *Client) Close() error { return c.rdb.Close() }

func (c *Client) Ping(ctx context.Context) error { return c.rdb.Ping(ctx).Err() }

func balKey(cid int64) string          { return fmt.Sprintf("rg:balance:%d", cid) }
func infZKey(tid int64) string         { return fmt.Sprintf("rg:inflight_z:%d", tid) }
func resKey(cid int64) string          { return fmt.Sprintf("rg:reserve:%d", cid) }
func resTotKey(cid int64) string       { return fmt.Sprintf("rg:reserve_total:%d", cid) }
func resZKey(cid int64) string         { return fmt.Sprintf("rg:reserve_z:%d", cid) }
func tokResKey(tid int64) string       { return fmt.Sprintf("rg:tok_reserve:%d", tid) }
func tokResTotKey(tid int64) string    { return fmt.Sprintf("rg:tok_reserve_total:%d", tid) }
func tokResZKey(tid int64) string      { return fmt.Sprintf("rg:tok_reserve_z:%d", tid) }
func dirtyKey(cid int64) string        { return fmt.Sprintf("rg:sync_dirty:%d", cid) }
func globalPauseKey() string           { return "rg:paused:global" }
func settledKey(rid string) string     { return "rg:settled:" + rid }
func tokCacheKey(prefix string) string { return "rg:tok:" + prefix }
func custVerKey(cid int64) string      { return fmt.Sprintf("rg:cust_ver:%d", cid) }

func (c *Client) TryAdmit(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, estimated money.MicroYuan, concurrencyMax int, arrearsLimitMicro int64) (ports.AdmissionResult, error) {
	return c.TryAdmitWithToken(ctx, reqID, customerID, tokenID, estimated, concurrencyMax, arrearsLimitMicro, -1)
}

func (c *Client) TryAdmitWithToken(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, estimated money.MicroYuan, concurrencyMax int, arrearsLimitMicro, tokenRemainMicro int64) (ports.AdmissionResult, error) {
	if concurrencyMax <= 0 {
		concurrencyMax = 1
	}
	lease := c.leaseTTLSec
	if lease <= 0 {
		lease = defaultLeaseTTLSeconds
	}
	keys := []string{
		balKey(customerID),
		infZKey(tokenID),
		resKey(customerID),
		resTotKey(customerID),
		dirtyKey(customerID),
		globalPauseKey(),
		resZKey(customerID),
	}
	if tokenRemainMicro >= 0 && tokenID > 0 {
		keys = append(keys, tokResKey(tokenID), tokResTotKey(tokenID), tokResZKey(tokenID))
	}
	nowUnix := time.Now().UTC().Unix()
	res, err := c.admissionLua.Run(ctx, c.rdb, keys, reqID.String(), estimated.Int64(), concurrencyMax, arrearsLimitMicro, nowUnix, lease, tokenRemainMicro).Int()
	if err != nil {
		return ports.AdmitPaused, err
	}
	return ports.AdmissionResult(res), nil
}

func (c *Client) Release(ctx context.Context, reqID requestid.ID, customerID, tokenID int64) error {
	keys := []string{
		infZKey(tokenID),
		resKey(customerID),
		resTotKey(customerID),
		resZKey(customerID),
	}
	if tokenID > 0 {
		keys = append(keys, tokResKey(tokenID), tokResTotKey(tokenID), tokResZKey(tokenID))
	}
	return c.releaseLua.Run(ctx, c.rdb, keys, reqID.String()).Err()
}

func (c *Client) Deduct(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, cost money.MicroYuan) (bool, money.MicroYuan, error) {
	keys := []string{
		balKey(customerID),
		infZKey(tokenID),
		resKey(customerID),
		resTotKey(customerID),
		settledKey(reqID.String()),
		resZKey(customerID),
	}
	if tokenID > 0 {
		keys = append(keys, tokResKey(tokenID), tokResTotKey(tokenID), tokResZKey(tokenID))
	}
	vals, err := c.deductLua.Run(ctx, c.rdb, keys, reqID.String(), cost.Int64(), c.settledTTLSec).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	if len(vals) < 2 {
		return false, 0, fmt.Errorf("redis deduct: unexpected result length %d", len(vals))
	}
	return vals[0] == 1, money.MicroYuan(vals[1]), nil
}

func (c *Client) ClearStaleLeases(ctx context.Context, customerID int64) error {
	pipe := c.rdb.TxPipeline()
	pipe.Del(ctx, resKey(customerID))
	pipe.Del(ctx, resTotKey(customerID))
	pipe.Del(ctx, resZKey(customerID))
	_, err := pipe.Exec(ctx)
	return err
}

func (c *Client) Credit(ctx context.Context, customerID int64, amount money.MicroYuan) (money.MicroYuan, error) {
	val, err := c.rdb.IncrBy(ctx, balKey(customerID), amount.Int64()).Result()
	return money.MicroYuan(val), err
}

func (c *Client) SetBalance(ctx context.Context, customerID int64, balance money.MicroYuan) error {
	return c.rdb.Set(ctx, balKey(customerID), strconv.FormatInt(balance.Int64(), 10), 0).Err()
}

func (c *Client) Balance(ctx context.Context, customerID int64) (money.MicroYuan, error) {
	s, err := c.rdb.Get(ctx, balKey(customerID)).Result()
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseInt(s, 10, 64)
	return money.MicroYuan(v), err
}

func (c *Client) ReservedTotal(ctx context.Context, customerID int64) (money.MicroYuan, error) {
	s, err := c.rdb.Get(ctx, resTotKey(customerID)).Result()
	if err == goredis.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseInt(s, 10, 64)
	return money.MicroYuan(v), err
}

func (c *Client) SetSyncDirty(ctx context.Context, customerID int64, dirty bool) error {
	if dirty {
		return c.rdb.Set(ctx, dirtyKey(customerID), "1", 0).Err()
	}
	return c.rdb.Del(ctx, dirtyKey(customerID)).Err()
}

func (c *Client) IsSyncDirty(ctx context.Context, customerID int64) (bool, error) {
	s, err := c.rdb.Get(ctx, dirtyKey(customerID)).Result()
	if err == goredis.Nil {
		return false, nil
	}
	return s == "1", err
}

func (c *Client) SetGlobalPaused(ctx context.Context, paused bool) error {
	if paused {
		return c.rdb.Set(ctx, globalPauseKey(), "1", 0).Err()
	}
	return c.rdb.Del(ctx, globalPauseKey()).Err()
}

func (c *Client) IsGlobalPaused(ctx context.Context) (bool, error) {
	s, err := c.rdb.Get(ctx, globalPauseKey()).Result()
	if err == goredis.Nil {
		return false, nil
	}
	return s == "1", err
}

func (c *Client) GetTokenCache(ctx context.Context, prefix string) (ports.TokenCacheEntry, bool, error) {
	s, err := c.rdb.Get(ctx, tokCacheKey(prefix)).Result()
	if err == goredis.Nil {
		return ports.TokenCacheEntry{}, false, nil
	}
	if err != nil {
		return ports.TokenCacheEntry{}, false, err
	}
	var e ports.TokenCacheEntry
	if err := json.Unmarshal([]byte(s), &e); err != nil {
		return ports.TokenCacheEntry{}, false, err
	}
	return e, true, nil
}

func (c *Client) SetTokenCache(ctx context.Context, prefix string, entry ports.TokenCacheEntry, ttl time.Duration) error {
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, tokCacheKey(prefix), b, ttl).Err()
}

func (c *Client) InvalidateToken(ctx context.Context, prefix string) error {
	return c.rdb.Del(ctx, tokCacheKey(prefix)).Err()
}

var monotonicVerLua = goredis.NewScript(`
local cur = redis.call('GET', KEYS[1])
local next = tonumber(ARGV[1])
if not cur or next > tonumber(cur) then
  redis.call('SET', KEYS[1], tostring(next))
  return next
end
return tonumber(cur)
`)

func (c *Client) SetCustomerVersion(ctx context.Context, customerID int64, version int) error {
	return monotonicVerLua.Run(ctx, c.rdb, []string{custVerKey(customerID)}, version).Err()
}

func (c *Client) GetCustomerVersion(ctx context.Context, customerID int64) (int, bool, error) {
	s, err := c.rdb.Get(ctx, custVerKey(customerID)).Result()
	if err == goredis.Nil {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	v, err := strconv.Atoi(s)
	return v, err == nil, err
}
