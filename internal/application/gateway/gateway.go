package gateway

import "errors"

var ErrNotImplemented = errors.New("gateway: not implemented")

// Gateway 用例入口骨架。TODO: 按 README 编排 domain 与 ports。
type Gateway struct{}
