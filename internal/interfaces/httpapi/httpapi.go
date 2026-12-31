package httpapi

import "errors"

var ErrNotImplemented = errors.New("httpapi: not implemented")

// Routes 路由表骨架。每个路由必须显式声明权限，未声明则启动失败（防漏鉴权）。
type Route struct {
	Method string
	Path   string // /anthropic/v1/messages | /openai/v1/chat/completions | /openai/v1/responses
	Auth   string // customer | admin | public，必填
}
