package observability

import (
	"sync"
	"sync/atomic"
	"time"
)

// Health 每模块健康状态汇总。
type Health struct {
	Module string `json:"module"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Metrics 线程安全的轻量计数器（不引外部依赖，支持控制台状态与 /metrics 输出）。
type Metrics struct {
	RequestsTotal        atomic.Int64
	RequestsOK           atomic.Int64
	RequestsError        atomic.Int64
	RequestsDisconnected atomic.Int64
	InsufficientBalance  atomic.Int64
	AdmissionRejected    atomic.Int64
	SettlementFailures   atomic.Int64
	RedisSyncFailures    atomic.Int64
	UpstreamSwitches     atomic.Int64
	CircuitOpens         atomic.Int64
	AlertsTotal          atomic.Int64

	mu     sync.RWMutex
	alerts []Alert
}

// Alert 运维/账务告警事件（保留最近 100 条供管理端查看）。
type Alert struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Code    string    `json:"code"`
	Message string    `json:"message"`
}

func NewMetrics() *Metrics { return &Metrics{} }

func (m *Metrics) RecordAlert(level, code, message string) {
	m.AlertsTotal.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.alerts = append(m.alerts, Alert{
		Time:    time.Now().UTC(),
		Level:   level,
		Code:    code,
		Message: message,
	})
	if len(m.alerts) > 100 {
		m.alerts = m.alerts[len(m.alerts)-100:]
	}
}

func (m *Metrics) RecentAlerts() []Alert {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Alert, len(m.alerts))
	copy(out, m.alerts)
	return out
}

// Snapshot 返回只读指标快照。
func (m *Metrics) Snapshot() map[string]int64 {
	return map[string]int64{
		"requests_total":        m.RequestsTotal.Load(),
		"requests_ok":           m.RequestsOK.Load(),
		"requests_error":        m.RequestsError.Load(),
		"requests_disconnected": m.RequestsDisconnected.Load(),
		"insufficient_balance":  m.InsufficientBalance.Load(),
		"admission_rejected":    m.AdmissionRejected.Load(),
		"settlement_failures":   m.SettlementFailures.Load(),
		"redis_sync_failures":   m.RedisSyncFailures.Load(),
		"upstream_switches":     m.UpstreamSwitches.Load(),
		"circuit_opens":         m.CircuitOpens.Load(),
		"alerts_total":          m.AlertsTotal.Load(),
	}
}
