package settlement

import "errors"

var ErrNotImplemented = errors.New("settlement: not implemented")

// Settler 用例入口骨架。TODO: 按 README 编排 domain 与 ports。
type Settler struct{}
