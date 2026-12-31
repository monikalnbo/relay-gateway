package shared

import (
	"errors"
	"net/http"
)

// 跨层领域错误哨兵：interfaces 层按协议映射为官方信封与状态码，永不透传内部/上游原文。
var (
	ErrInsufficientBalance = errors.New("insufficient_balance")
	ErrBusy                = errors.New("server_busy")
	ErrAdmissionPaused     = errors.New("admission_paused")
	ErrUnauthorized        = errors.New("unauthorized")
	ErrForbidden           = errors.New("forbidden")
	ErrNotFound            = errors.New("not_found")
	ErrInvalidRequest      = errors.New("invalid_request")
	ErrUpstream            = errors.New("upstream_error")
	ErrUpstreamRateLimited = errors.New("upstream_rate_limited")
	ErrConflict            = errors.New("conflict")
	ErrDuplicate           = errors.New("duplicate")
	ErrSSRFBlocked         = errors.New("ssrf_blocked")
)

// SafeError 携带对外安全消息的错误包装（可 errors.Is 匹配底层哨兵）。
type SafeError struct {
	Sentinel error
	Message  string
	Param    string
}

func (e *SafeError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Sentinel.Error()
}

func (e *SafeError) Unwrap() error { return e.Sentinel }

// NewSafeError 构造带客户端安全提示的错误。
func NewSafeError(sentinel error, msg string) error {
	return &SafeError{Sentinel: sentinel, Message: msg}
}

// NewParamError 构造带字段名的参数错误。
func NewParamError(param, msg string) error {
	return &SafeError{Sentinel: ErrInvalidRequest, Message: msg, Param: param}
}

// StatusCodeForConsole 将错误映射为控制台 HTTP 状态码。
func StatusCodeForConsole(err error) int {
	switch {
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrSSRFBlocked):
		return http.StatusBadRequest
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ErrInsufficientBalance):
		return http.StatusPaymentRequired
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrConflict), errors.Is(err, ErrDuplicate):
		return http.StatusConflict
	case errors.Is(err, ErrBusy), errors.Is(err, ErrAdmissionPaused):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrUpstream), errors.Is(err, ErrUpstreamRateLimited):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}
