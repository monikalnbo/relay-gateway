package customer

import "github.com/monikalnbo/relay-gateway/internal/domain/money"

type Status string

const (
	StatusActive  Status = "active"
	StatusFrozen  Status = "frozen"
	StatusArrears Status = "arrears" // 欠费：余额 < 0，止损禁调用
)

type Customer struct {
	ID           int64
	Name         string
	PasswordHash string // Argon2id/bcrypt，永不明文
	Balance      money.MicroYuan
	GroupID      int64
	Status       Status
}

// CanCall 余额 >= 0 且未冻结才允许发起调用；一次调用可扣成负数。
func (c Customer) CanCall() bool { return c.Status != StatusFrozen && !c.Balance.Negative() }
