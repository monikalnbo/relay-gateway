package ports

import (
	"context"

	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
)

// LedgerRepository PostgreSQL 账本（最终账目）。参数化查询，短事务，固定加锁顺序。
type LedgerRepository interface {
	AppendConsumption(ctx context.Context, id requestid.ID, customerID int64, cost money.MicroYuan) error
	AppendRecharge(ctx context.Context, customerID int64, amount money.MicroYuan, kind string) error
}

// Admission Redis 实时准入：余额>=0、并发计数、欠费标记。整数微元，Lua 原子执行。
type Admission interface {
	TryAdmit(ctx context.Context, customerID, tokenID int64) (bool, error)
	Release(ctx context.Context, customerID, tokenID int64) error
	Deduct(ctx context.Context, customerID int64, cost money.MicroYuan) error
	Balance(ctx context.Context, customerID int64) (money.MicroYuan, error)
}

// Upstream 上游调用。密钥在 infrastructure 内解密、只存内存，不经 application 明文传递。
type Upstream interface {
	Call(ctx context.Context, channelID int64, payload []byte, onChunk func([]byte) error) (usageTokens [2]int64, err error)
}

// IDGenerator 生成 request_id（密码学随机）。
type IDGenerator interface{ NewID() requestid.ID }
