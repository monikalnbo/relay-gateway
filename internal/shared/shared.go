package shared

import "errors"

// ErrInsufficientBalance 余额不足（欠费止损），interfaces 层按协议封装为 402 官方信封。
var ErrInsufficientBalance = errors.New("insufficient_balance")
