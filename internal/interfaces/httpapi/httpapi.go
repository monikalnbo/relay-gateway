package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/monikalnbo/relay-gateway/internal/application/gateway"
	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/console"
	"github.com/monikalnbo/relay-gateway/internal/observability"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Route 路由表声明。每个路由必须显式声明权限（public | customer | admin），未声明则启动失败（防漏鉴权）。
type Route struct {
	Method  string
	Path    string
	Auth    string // public | customer | admin，必填
	Handler http.HandlerFunc
}

type reqIDCtxKey struct{}

func RequestIDFromContext(ctx context.Context) requestid.ID {
	id, _ := ctx.Value(reqIDCtxKey{}).(requestid.ID)
	return id
}

// Server HTTP API 与静态托管服务。
type Server struct {
	Gateway        *gateway.Gateway
	Console        *console.Handler
	IDGen          ports.IDGenerator
	TrustedProxies []netip.Prefix
	WebDir         string
	EmbeddedFS     fs.FS
	MaxBodyBytes   int64
	HealthCheck    func(ctx context.Context) []observability.Health
	Logger         ports.Logger
}

// ValidateRoutes 硬规则：任何未声明合法 Auth 的路由直接拒绝启动。
func ValidateRoutes(routes []Route) error {
	for _, rt := range routes {
		if rt.Method == "" || rt.Path == "" {
			return fmt.Errorf("httpapi: route missing method or path: %+v", rt)
		}
		switch rt.Auth {
		case "public", "customer", "admin":
		default:
			return fmt.Errorf("httpapi: route %s %s missing valid auth declaration (got %q)", rt.Method, rt.Path, rt.Auth)
		}
		if rt.Handler == nil {
			return fmt.Errorf("httpapi: route %s %s has nil handler", rt.Method, rt.Path)
		}
	}
	return nil
}

// BuildRoutes 返回完整显式权限路由表（API 路由优先于静态通配，防吞 API 404/未授权）。
func (s *Server) BuildRoutes() []Route {
	c := s.Console
	routes := []Route{
		// Public health
		{Method: http.MethodGet, Path: "/healthz", Auth: "public", Handler: s.handleHealthz},
		{Method: http.MethodGet, Path: "/readyz", Auth: "public", Handler: s.handleReadyz},

		// Protocol entrypoints (API key auth inside gateway)
		{Method: http.MethodGet, Path: "/v1/models", Auth: "customer", Handler: s.handleListModels},
		{Method: http.MethodGet, Path: "/openai/v1/models", Auth: "customer", Handler: s.handleListModels},
		{Method: http.MethodPost, Path: "/v1/chat/completions", Auth: "customer", Handler: s.handleProtocol(protocol.KindOpenAIChat)},
		{Method: http.MethodPost, Path: "/v1/responses", Auth: "customer", Handler: s.handleProtocol(protocol.KindOpenAIResponses)},
		{Method: http.MethodPost, Path: "/v1/messages", Auth: "customer", Handler: s.handleProtocol(protocol.KindAnthropicMessages)},
		{Method: http.MethodPost, Path: "/v1/embeddings", Auth: "customer", Handler: s.handleProtocol(protocol.KindOpenAIEmbeddings)},
		{Method: http.MethodPost, Path: "/anthropic/v1/messages", Auth: "customer", Handler: s.handleProtocol(protocol.KindAnthropicMessages)},
		{Method: http.MethodPost, Path: "/openai/v1/chat/completions", Auth: "customer", Handler: s.handleProtocol(protocol.KindOpenAIChat)},
		{Method: http.MethodPost, Path: "/openai/v1/responses", Auth: "customer", Handler: s.handleProtocol(protocol.KindOpenAIResponses)},
		{Method: http.MethodPost, Path: "/openai/v1/embeddings", Auth: "customer", Handler: s.handleProtocol(protocol.KindOpenAIEmbeddings)},
		{Method: http.MethodPost, Path: "/v1beta/models/{action...}", Auth: "customer", Handler: s.handleGemini},
	}
	if c != nil {
		routes = append(routes,
			// Public site metadata, pricing, registration & login
			Route{Method: http.MethodGet, Path: "/console/site", Auth: "public", Handler: c.SiteInfo},
			Route{Method: http.MethodGet, Path: "/console/pricing", Auth: "public", Handler: c.PublicPricing},
			Route{Method: http.MethodPost, Path: "/console/register", Auth: "public", Handler: c.Register},
			Route{Method: http.MethodPost, Path: "/console/login", Auth: "public", Handler: c.Login},
			Route{Method: http.MethodPost, Path: "/console/admin/login", Auth: "public", Handler: c.AdminLogin},
			Route{Method: http.MethodPost, Path: "/console/logout", Auth: "public", Handler: c.Logout},

			// Customer console (strictly scoped to session customer_id)
			Route{Method: http.MethodPost, Path: "/console/password", Auth: "customer", Handler: c.RequireAuth(false, c.ChangePassword)},
			Route{Method: http.MethodGet, Path: "/console/me", Auth: "customer", Handler: c.RequireAuth(false, c.Me)},
			Route{Method: http.MethodGet, Path: "/console/balance", Auth: "customer", Handler: c.RequireAuth(false, c.Balance)},
			Route{Method: http.MethodGet, Path: "/console/bills", Auth: "customer", Handler: c.RequireAuth(false, c.Bills)},
			Route{Method: http.MethodGet, Path: "/console/bills/{request_id}", Auth: "customer", Handler: c.RequireAuth(false, c.BillDetail)},
			Route{Method: http.MethodGet, Path: "/console/ledger", Auth: "customer", Handler: c.RequireAuth(false, c.LedgerList)},
			Route{Method: http.MethodGet, Path: "/console/groups", Auth: "customer", Handler: c.RequireAuth(false, c.CustomerGroups)},
			Route{Method: http.MethodGet, Path: "/console/stats", Auth: "customer", Handler: c.RequireAuth(false, c.CustomerStats)},
			Route{Method: http.MethodGet, Path: "/console/aff", Auth: "customer", Handler: c.RequireAuth(false, c.AffInfo)},
			Route{Method: http.MethodPost, Path: "/console/redeem", Auth: "customer", Handler: c.RequireAuth(false, c.Redeem)},
			Route{Method: http.MethodGet, Path: "/console/tokens", Auth: "customer", Handler: c.RequireAuth(false, c.ListTokens)},
			Route{Method: http.MethodPost, Path: "/console/tokens", Auth: "customer", Handler: c.RequireAuth(false, c.CreateToken)},
			Route{Method: http.MethodPatch, Path: "/console/tokens/{id}", Auth: "customer", Handler: c.RequireAuth(false, c.UpdateMyToken)},
			Route{Method: http.MethodPost, Path: "/console/tokens/{id}/revoke", Auth: "customer", Handler: c.RequireAuth(false, c.RevokeMyToken)},

			// Admin API (strictly separated prefix /admin/v1/* + role=admin)
			Route{Method: http.MethodGet, Path: "/admin/v1/options", Auth: "admin", Handler: c.RequireAuth(true, c.AdminGetOptions)},
			Route{Method: http.MethodPut, Path: "/admin/v1/options", Auth: "admin", Handler: c.RequireAuth(true, c.AdminUpdateOptions)},
			Route{Method: http.MethodGet, Path: "/admin/v1/redemptions", Auth: "admin", Handler: c.RequireAuth(true, c.AdminListRedemptions)},
			Route{Method: http.MethodPost, Path: "/admin/v1/redemptions", Auth: "admin", Handler: c.RequireAuth(true, c.AdminGenerateRedemptions)},
			Route{Method: http.MethodPost, Path: "/admin/v1/redemptions/{id}/disable", Auth: "admin", Handler: c.RequireAuth(true, c.AdminDisableRedemption)},
			Route{Method: http.MethodGet, Path: "/admin/v1/stats/overview", Auth: "admin", Handler: c.RequireAuth(true, c.AdminStatsOverview)},
			Route{Method: http.MethodGet, Path: "/admin/v1/bills", Auth: "admin", Handler: c.RequireAuth(true, c.AdminSearchBills)},
			Route{Method: http.MethodGet, Path: "/admin/v1/customers", Auth: "admin", Handler: c.RequireAuth(true, c.AdminListCustomers)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers", Auth: "admin", Handler: c.RequireAuth(true, c.AdminCreateCustomer)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers/batch-group", Auth: "admin", Handler: c.RequireAuth(true, c.AdminBatchGroup)},
			Route{Method: http.MethodGet, Path: "/admin/v1/customers/{id}", Auth: "admin", Handler: c.RequireAuth(true, c.AdminCustomerDetail)},
			Route{Method: http.MethodPatch, Path: "/admin/v1/customers/{id}", Auth: "admin", Handler: c.RequireAuth(true, c.AdminUpdateCustomer)},
			Route{Method: http.MethodPut, Path: "/admin/v1/customers/{id}/groups", Auth: "admin", Handler: c.RequireAuth(true, c.AdminSetCustomerGroups)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers/{id}/status", Auth: "admin", Handler: c.RequireAuth(true, c.AdminSetCustomerStatus)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers/{id}/reset-password", Auth: "admin", Handler: c.RequireAuth(true, c.AdminResetCustomerPassword)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers/{id}/recharge", Auth: "admin", Handler: c.RequireAuth(true, c.AdminRecharge)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers/{id}/rebuild-balance", Auth: "admin", Handler: c.RequireAuth(true, c.AdminRebuildBalance)},
			Route{Method: http.MethodPost, Path: "/admin/v1/customers/{id}/tokens", Auth: "admin", Handler: c.RequireAuth(true, c.AdminCreateCustomerToken)},
			Route{Method: http.MethodPatch, Path: "/admin/v1/tokens/{id}", Auth: "admin", Handler: c.RequireAuth(true, c.AdminUpdateToken)},
			Route{Method: http.MethodPost, Path: "/admin/v1/tokens/{id}/revoke", Auth: "admin", Handler: c.RequireAuth(true, c.AdminRevokeToken)},
			Route{Method: http.MethodGet, Path: "/admin/v1/groups", Auth: "admin", Handler: c.RequireAuth(true, c.AdminListGroups)},
			Route{Method: http.MethodPost, Path: "/admin/v1/groups", Auth: "admin", Handler: c.RequireAuth(true, c.AdminCreateGroup)},
			Route{Method: http.MethodGet, Path: "/admin/v1/groups/{id}", Auth: "admin", Handler: c.RequireAuth(true, c.AdminGroupDetail)},
			Route{Method: http.MethodPatch, Path: "/admin/v1/groups/{id}", Auth: "admin", Handler: c.RequireAuth(true, c.AdminUpdateGroup)},
			Route{Method: http.MethodPut, Path: "/admin/v1/groups/{id}/models", Auth: "admin", Handler: c.RequireAuth(true, c.AdminReplaceGroupModels)},
			Route{Method: http.MethodPut, Path: "/admin/v1/groups/{id}/channels", Auth: "admin", Handler: c.RequireAuth(true, c.AdminReplaceGroupChannels)},
			Route{Method: http.MethodPut, Path: "/admin/v1/groups/{id}/members", Auth: "admin", Handler: c.RequireAuth(true, c.AdminSetGroupMembers)},
			Route{Method: http.MethodGet, Path: "/admin/v1/channels", Auth: "admin", Handler: c.RequireAuth(true, c.AdminListChannels)},
			Route{Method: http.MethodPost, Path: "/admin/v1/channels", Auth: "admin", Handler: c.RequireAuth(true, c.AdminCreateChannel)},
			Route{Method: http.MethodPatch, Path: "/admin/v1/channels/{id}", Auth: "admin", Handler: c.RequireAuth(true, c.AdminUpdateChannel)},
			Route{Method: http.MethodPost, Path: "/admin/v1/channels/{id}/probe", Auth: "admin", Handler: c.RequireAuth(true, c.AdminProbeChannel)},
			Route{Method: http.MethodPost, Path: "/admin/v1/channels/{id}/test", Auth: "admin", Handler: c.RequireAuth(true, c.AdminTestChannel)},
			Route{Method: http.MethodPost, Path: "/admin/v1/channels/{id}/health", Auth: "admin", Handler: c.RequireAuth(true, c.AdminSetChannelHealth)},
			Route{Method: http.MethodPost, Path: "/admin/v1/channels/{id}/rotate-key", Auth: "admin", Handler: c.RequireAuth(true, c.AdminRotateChannelKey)},
			Route{Method: http.MethodPost, Path: "/admin/v1/master-key/rotate", Auth: "admin", Handler: c.RequireAuth(true, c.AdminRotateMasterKey)},
			Route{Method: http.MethodGet, Path: "/admin/v1/audit-logs", Auth: "admin", Handler: c.RequireAuth(true, c.AdminAuditLogs)},
			Route{Method: http.MethodGet, Path: "/admin/v1/system/status", Auth: "admin", Handler: c.RequireAuth(true, c.AdminSystemStatus)},
		)
	}
	return routes
}

// Handler 构造总路由器：API 路由组与静态路由组严格隔离。
func (s *Server) Handler() (http.Handler, error) {
	routes := s.BuildRoutes()
	if err := ValidateRoutes(routes); err != nil {
		return nil, err
	}

	apiMux := http.NewServeMux()
	for _, rt := range routes {
		apiMux.HandleFunc(rt.Method+" "+rt.Path, rt.Handler)
	}
	// API 子路由组自带 404 信封，禁止被静态页面兜底吞掉
	apiMux.HandleFunc("/v1/", s.apiNotFound(protocol.KindOpenAIChat))
	apiMux.HandleFunc("/v1beta/", s.apiNotFound(protocol.KindGeminiGenerate))
	apiMux.HandleFunc("/anthropic/", s.apiNotFound(protocol.KindAnthropicMessages))
	apiMux.HandleFunc("/openai/", s.apiNotFound(protocol.KindOpenAIChat))
	apiMux.HandleFunc("/console/", s.consoleNotFound)
	apiMux.HandleFunc("/admin/", s.consoleNotFound)

	staticHandler := s.buildStaticHandler()

	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 每个响应强制生成并回写 x-request-id
		reqID := s.newRequestID()
		w.Header().Set("x-request-id", reqID.String())
		// 安全响应头
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")

		r = r.WithContext(context.WithValue(r.Context(), reqIDCtxKey{}, reqID))

		p := r.URL.Path
		if isAPIPrefix(p) {
			apiMux.ServeHTTP(w, r)
			return
		}
		staticHandler.ServeHTTP(w, r)
	})
	return root, nil
}

func isAPIPrefix(p string) bool {
	return p == "/healthz" || p == "/readyz" ||
		strings.HasPrefix(p, "/v1/") ||
		strings.HasPrefix(p, "/v1beta/") ||
		strings.HasPrefix(p, "/anthropic/") ||
		strings.HasPrefix(p, "/openai/") ||
		strings.HasPrefix(p, "/console/") ||
		strings.HasPrefix(p, "/admin/")
}

func (s *Server) newRequestID() requestid.ID {
	if s.IDGen != nil {
		if id, err := s.IDGen.NewID(); err == nil && id.Valid() {
			return id
		}
	}
	id, _ := requestid.Generate()
	return id
}

// ClientIP C3: 仅当对端 IP 命中显式配置的 TrustedProxies CIDR 时才信任 X-Forwarded-For；
// 否则一律返回真实对端 IP，防止伪造污染账单与绕过限流。
func (s *Server) ClientIP(r *http.Request) string {
	return ExtractClientIP(r, s.TrustedProxies)
}

func ExtractClientIP(r *http.Request, trusted []netip.Prefix) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	peerAddr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return ""
	}
	peerAddr = peerAddr.Unmap()

	isTrusted := false
	for _, pfx := range trusted {
		if pfx.Contains(peerAddr) {
			isTrusted = true
			break
		}
	}
	if !isTrusted {
		return peerAddr.String()
	}

	// 读取全部 X-Forwarded-For 头并从右向左跳过可信反代，防止多头走私伪造
	headers := r.Header.Values("X-Forwarded-For")
	if len(headers) == 0 {
		return peerAddr.String()
	}
	for hIdx := len(headers) - 1; hIdx >= 0; hIdx-- {
		parts := strings.Split(headers[hIdx], ",")
		for i := len(parts) - 1; i >= 0; i-- {
			cand, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
			if err != nil {
				continue
			}
			cand = cand.Unmap()
			trustedHop := false
			for _, pfx := range trusted {
				if pfx.Contains(cand) {
					trustedHop = true
					break
				}
			}
			if !trustedHop {
				return cand.String()
			}
		}
	}
	return peerAddr.String()
}

// ---------------------------------------------------------------------------
// Health
// ---------------------------------------------------------------------------

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	status := http.StatusOK
	var checks []observability.Health
	if s.HealthCheck != nil {
		checks = s.HealthCheck(r.Context())
		for _, c := range checks {
			if !c.OK {
				status = http.StatusServiceUnavailable
			}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     status == http.StatusOK,
		"checks": checks,
	})
}

// ---------------------------------------------------------------------------
// Protocol handlers
// ---------------------------------------------------------------------------

func extractAPIKey(kind protocol.Kind, r *http.Request) string {
	switch kind {
	case protocol.KindAnthropicMessages:
		if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
			return k
		}
	case protocol.KindGeminiGenerate:
		if k := strings.TrimSpace(r.Header.Get("x-goog-api-key")); k != "" {
			return k
		}
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		if k := strings.TrimSpace(r.URL.Query().Get("key")); k != "" {
			return k
		}
		return strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	return strings.TrimSpace(r.Header.Get("x-goog-api-key"))
}

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	if s.Gateway == nil {
		s.writeProtoErr(w, protocol.KindOpenAIChat, shared.ErrBusy, reqID)
		return
	}
	apiKey := extractAPIKey(protocol.KindOpenAIChat, r)
	if apiKey == "" {
		s.writeProtoErr(w, protocol.KindOpenAIChat, shared.NewSafeError(shared.ErrUnauthorized, "缺少 API 令牌"), reqID)
		return
	}
	models, err := s.Gateway.ListAuthorizedModels(r.Context(), apiKey, s.ClientIP(r))
	if err != nil {
		s.writeProtoErr(w, protocol.KindOpenAIChat, err, reqID)
		return
	}
	type modelObj struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]modelObj, 0, len(models))
	for _, m := range models {
		data = append(data, modelObj{ID: m, Object: "model", OwnedBy: "relay-gateway"})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (s *Server) handleGemini(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	action := strings.TrimSpace(r.PathValue("action"))
	modelHint, streamHint, ok := protocol.ExtractGeminiPathModelAndStream(action)
	if !ok {
		s.writeProtoErr(w, protocol.KindGeminiGenerate, shared.NewSafeError(shared.ErrNotFound, "不支持的 Gemini 接口动作（仅支持 :generateContent 与 :streamGenerateContent）"), reqID)
		return
	}
	s.dispatchProtocol(w, r, protocol.KindGeminiGenerate, modelHint, streamHint)
}

func (s *Server) handleProtocol(kind protocol.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.dispatchProtocol(w, r, kind, "", false)
	}
}

func (s *Server) dispatchProtocol(w http.ResponseWriter, r *http.Request, kind protocol.Kind, modelHint string, streamHint bool) {
	reqID := RequestIDFromContext(r.Context())
	if s.Gateway == nil {
		s.writeProtoErr(w, kind, shared.ErrBusy, reqID)
		return
	}
	apiKey := extractAPIKey(kind, r)
	if apiKey == "" {
		s.writeProtoErr(w, kind, shared.NewSafeError(shared.ErrUnauthorized, "缺少 API 令牌"), reqID)
		return
	}
	maxBytes := s.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	payload, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil || int64(len(payload)) > maxBytes {
		s.writeProtoErr(w, kind, shared.NewSafeError(shared.ErrInvalidRequest, "请求体过大或读取失败"), reqID)
		return
	}

	flusher, _ := w.(http.Flusher)
	headersWritten := false

	resp, err := s.Gateway.Handle(r.Context(), gateway.HandleRequest{
		RequestID:  reqID,
		APIKey:     apiKey,
		Kind:       kind,
		ModelHint:  modelHint,
		StreamHint: streamHint,
		Payload:    payload,
		ClientIP:   s.ClientIP(r),
		OnRawEvent: func(raw []byte) error {
			if !headersWritten {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				w.WriteHeader(http.StatusOK)
				headersWritten = true
			}
			if _, wErr := w.Write(raw); wErr != nil {
				return wErr
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		},
	})
	if err != nil {
		if !headersWritten {
			s.writeProtoErr(w, kind, err, reqID)
		}
		return
	}
	if resp.Stream {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp.Body)
}

func (s *Server) writeProtoErr(w http.ResponseWriter, kind protocol.Kind, err error, reqID requestid.ID) {
	status, body := protocol.FormatErrorEnvelope(kind, err, reqID.String())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Server) apiNotFound(kind protocol.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reqID := RequestIDFromContext(r.Context())
		s.writeProtoErr(w, kind, shared.NewSafeError(shared.ErrNotFound, "接口不存在"), reqID)
	}
}

func (s *Server) consoleNotFound(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":       "not_found",
			"message":    "接口不存在",
			"request_id": reqID.String(),
		},
	})
}

// ---------------------------------------------------------------------------
// Static web handler (C4: symlink traversal protection + no dir listing)
// ---------------------------------------------------------------------------

func (s *Server) buildStaticHandler() http.Handler {
	embedFS := s.EmbeddedFS
	if embedFS == nil {
		sub, err := fs.Sub(EmbeddedWeb, "embed")
		if err == nil {
			embedFS = sub
		} else {
			embedFS = EmbeddedWeb
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if s.WebDir != "" && dirHasFiles(s.WebDir) {
			if serveSafeExternalFile(w, r, s.WebDir) {
				return
			}
			// 外部目录存在且请求路径不存在/越权时严格 404，不回退泄露
			http.NotFound(w, r)
			return
		}
		// 回退内嵌默认前端
		reqPath := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+r.URL.Path)), "/")
		if reqPath == "" {
			reqPath = "index.html"
		}
		data, err := fs.ReadFile(embedFS, reqPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		setContentType(w, reqPath)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	})
}

func dirHasFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") && e.Name() != "README.md" {
			return true
		}
	}
	return false
}

// serveSafeExternalFile C4: 解析真实路径防 symlink 穿越，禁止目录浏览。
func serveSafeExternalFile(w http.ResponseWriter, r *http.Request, webDir string) bool {
	realRoot, err := filepath.EvalSymlinks(webDir)
	if err != nil {
		return false
	}
	realRoot, err = filepath.Abs(realRoot)
	if err != nil {
		return false
	}

	// 拒绝含空字节或原始 .. 的路径
	if strings.ContainsRune(r.URL.Path, 0) {
		return false
	}
	rel := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")
	if rel == "" {
		rel = "index.html"
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(seg, ".") {
			return false
		}
	}
	candidate := filepath.Join(realRoot, filepath.FromSlash(rel))

	// 检查候选路径是否存在且不越界
	linfo, err := os.Lstat(candidate)
	if err != nil {
		return false
	}
	// 解析软链接后的真实路径
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return false
	}
	realTarget, err = filepath.Abs(realTarget)
	if err != nil {
		return false
	}
	// 严格前缀边界判定：realTarget 必须等于 realRoot 或在 realRoot + sep 之下
	if realTarget != realRoot && !strings.HasPrefix(realTarget, realRoot+string(filepath.Separator)) {
		return false
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		// 即使在根内也校验目标不是目录
		tInfo, err := os.Stat(realTarget)
		if err != nil || tInfo.IsDir() {
			return false
		}
	}
	info, err := os.Stat(realTarget)
	if err != nil || info.IsDir() {
		return false // 禁止目录浏览
	}
	data, err := os.ReadFile(realTarget)
	if err != nil {
		return false
	}
	setContentType(w, realTarget)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
	return true
}

func setContentType(w http.ResponseWriter, filename string) {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == ".html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		return
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		w.Header().Set("Content-Type", ct)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
}

// CheckErrHelper 保留供测试引用。
var _ = errors.Is
