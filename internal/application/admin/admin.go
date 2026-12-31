package admin

import "errors"

var ErrNotImplemented = errors.New("admin: not implemented")

// Admin 用例入口骨架。TODO: 按 README 编排 domain 与 ports。
type Admin struct{}
