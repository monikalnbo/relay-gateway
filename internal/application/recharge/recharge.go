package recharge

import "errors"

var ErrNotImplemented = errors.New("recharge: not implemented")

// Recharger 用例入口骨架。TODO: 按 README 编排 domain 与 ports。
type Recharger struct{}
