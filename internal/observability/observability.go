package observability

// Health 每模块健康状态汇总。
type Health struct {
	Module string
	OK     bool
	Detail string
}
