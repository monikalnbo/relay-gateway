package console

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/admin"
	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/application/recharge"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
	"github.com/monikalnbo/relay-gateway/internal/observability"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

const SessionCookieName = "rg_session"

// loginLimiter 登录防暴力破解滑动窗口限流（按 IP 与 用户名 分别限流）。
type limiterEntry struct {
	hits []time.Time
	last time.Time
}

type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string]limiterEntry
	lastGC   time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		attempts: make(map[string]limiterEntry),
		lastGC:   time.Now(),
	}
}

func (l *loginLimiter) gcLocked(now time.Time) {
	if now.Sub(l.lastGC) < 5*time.Minute && len(l.attempts) < 4096 {
		return
	}
	staleBefore := now.Add(-2 * time.Hour)
	for k, ent := range l.attempts {
		if ent.last.Before(staleBefore) || len(ent.hits) == 0 {
			delete(l.attempts, k)
		}
	}
	// 硬上限兜底防内存无界增长
	if len(l.attempts) > 8192 {
		for k := range l.attempts {
			delete(l.attempts, k)
			if len(l.attempts) <= 4096 {
				break
			}
		}
	}
	l.lastGC = now
}

func (l *loginLimiter) allow(key string, max int, window time.Duration) bool {
	if max <= 0 {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-window)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gcLocked(now)
	ent := l.attempts[key]
	kept := ent.hits[:0]
	for _, t := range ent.hits {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.attempts, key)
		return true
	}
	ent.hits = kept
	l.attempts[key] = ent
	return len(kept) < max
}

func (l *loginLimiter) recordFail(key string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gcLocked(now)
	ent := l.attempts[key]
	ent.hits = append(ent.hits, now)
	ent.last = now
	l.attempts[key] = ent
}

func (l *loginLimiter) clear(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

// Handler 控制台与管理员 API 处理器。
type Handler struct {
	Customers    ports.CustomerRepository
	Tokens       ports.TokenRepository
	Groups       ports.GroupRepository
	Channels     ports.ChannelRepository
	Ledger       ports.LedgerRepository
	Stats        ports.StatsRepository
	Audit        ports.AuditRepository
	Options      ports.OptionsRepository
	Redemptions  ports.RedemptionRepository
	Admission    ports.Admission
	Queue        ports.PendingQueue
	Admin        *admin.Admin
	Recharger    *recharge.Recharger
	Hasher       ports.PasswordHasher
	Signer       ports.SessionSigner
	Metrics      *observability.Metrics
	SessionTTL   time.Duration
	CookieSecure bool
	MaxBodyBytes int64
	ClientIPFn   func(r *http.Request) string
	ReqIDFn      func(r *http.Request) requestid.ID

	limiterOnce sync.Once
	limiter     *loginLimiter
	regLimOnce  sync.Once
	regLim      *loginLimiter
}

func (h *Handler) getLimiter() *loginLimiter {
	h.limiterOnce.Do(func() {
		h.limiter = newLoginLimiter()
	})
	return h.limiter
}

func (h *Handler) getRegisterLimiter() *loginLimiter {
	h.regLimOnce.Do(func() {
		h.regLim = newLoginLimiter()
	})
	return h.regLim
}

type authCtxKey struct{}

// Principal 已鉴权的控制台会话主体。
type Principal struct {
	Customer customer.Customer
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(authCtxKey{}).(Principal)
	return p, ok
}

// RequireAuth C1 校验会话 Cookie（含同源 CSRF 防护）并回源核对 status != frozen 与 token_version。
func (h *Handler) RequireAuth(requireAdmin bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := verifySameOriginForMutation(r); err != nil {
			h.writeErr(w, r, err)
			return
		}
		ck, err := r.Cookie(SessionCookieName)
		if err != nil || ck.Value == "" {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "请先登录"))
			return
		}
		claims, err := h.Signer.Verify(ck.Value)
		if err != nil {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "登录已过期，请重新登录"))
			return
		}
		cust, err := h.Customers.GetByID(r.Context(), claims.CustomerID)
		if err != nil {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "账号不可用"))
			return
		}
		if cust.Status == customer.StatusFrozen {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "账号已冻结"))
			return
		}
		if cust.TokenVersion != claims.TokenVersion {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "会话已失效，请重新登录"))
			return
		}
		if cust.Role != claims.Role {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "会话角色校验失败，请重新登录"))
			return
		}
		if requireAdmin && cust.Role != customer.RoleAdmin {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "需要管理员权限"))
			return
		}
		ctx := context.WithValue(r.Context(), authCtxKey{}, Principal{Customer: cust})
		next(w, r.WithContext(ctx))
	}
}

func verifySameOriginForMutation(r *http.Request) error {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return nil
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		if sfs != "same-origin" && sfs != "same-site" && sfs != "none" {
			return shared.NewSafeError(shared.ErrForbidden, "跨站请求被拒绝")
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return shared.NewSafeError(shared.ErrForbidden, "跨站 Origin 被拒绝")
		}
	}
	return nil
}

func (h *Handler) clientIP(r *http.Request) string {
	if h.ClientIPFn != nil {
		return h.ClientIPFn(r)
	}
	return r.RemoteAddr
}

func (h *Handler) reqID(r *http.Request) string {
	if h.ReqIDFn != nil {
		return h.ReqIDFn(r).String()
	}
	return ""
}

func (h *Handler) actor(r *http.Request, p Principal) admin.Actor {
	return admin.Actor{
		CustomerID: p.Customer.ID,
		Role:       p.Customer.Role,
		ClientIP:   h.clientIP(r),
		RequestID:  h.reqID(r),
	}
}

func (h *Handler) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	maxBytes := h.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil || int64(len(body)) > maxBytes {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "请求体过大或读取失败"))
		return false
	}
	if err := json.Unmarshal(body, dst); err != nil {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "请求体不是合法 JSON"))
		return false
	}
	return true
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	status := shared.StatusCodeForConsole(err)
	code := "internal_error"
	msg := "内部服务错误"
	var se *shared.SafeError
	if errors.As(err, &se) {
		code = se.Sentinel.Error()
		msg = se.Message
	} else if err != nil {
		switch {
		case errors.Is(err, shared.ErrNotFound):
			code, msg = "not_found", "资源不存在"
		case errors.Is(err, shared.ErrUnauthorized):
			code, msg = "unauthorized", "未授权"
		case errors.Is(err, shared.ErrForbidden):
			code, msg = "forbidden", "无权限"
		case errors.Is(err, shared.ErrInvalidRequest), errors.Is(err, shared.ErrSSRFBlocked):
			code, msg = "invalid_request", err.Error()
		case errors.Is(err, shared.ErrConflict):
			code, msg = "conflict", "资源冲突"
		}
	}
	h.writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":       code,
			"message":    msg,
			"request_id": h.reqID(r),
		},
	})
}

// ---------------------------------------------------------------------------
// Public Auth (with login rate limiter)
// ---------------------------------------------------------------------------

func (h *Handler) issueSessionCookie(w http.ResponseWriter, cust customer.Customer) error {
	ttl := h.SessionTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	exp := time.Now().UTC().Add(ttl)
	tok, err := h.Signer.Sign(ports.SessionClaims{
		CustomerID:   cust.ID,
		Role:         cust.Role,
		TokenVersion: cust.TokenVersion,
		ExpiresAt:    exp.Unix(),
	})
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    tok,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		Secure:   h.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func constantTimeLoginMatch(loginID string, cust customer.Customer) bool {
	nameMatch := subtle.ConstantTimeCompare([]byte(loginID), []byte(cust.Name)) == 1
	emailMatch := false
	if cust.Email != "" {
		emailMatch = subtle.ConstantTimeCompare([]byte(strings.ToLower(loginID)), []byte(strings.ToLower(cust.Email))) == 1
	}
	return nameMatch || emailMatch
}

func (h *Handler) recordAuthAudit(ctx context.Context, r *http.Request, cust customer.Customer, action string, detail map[string]any) {
	if h.Admin == nil || h.Admin.Audit == nil {
		return
	}
	b, _ := json.Marshal(detail)
	_ = h.Admin.Audit.Append(ctx, ports.AuditEntry{
		ActorID:    cust.ID,
		ActorRole:  string(cust.Role),
		Action:     action,
		TargetType: "customer",
		TargetID:   strconv.FormatInt(cust.ID, 10),
		DetailJSON: string(b),
		ClientIP:   h.clientIP(r),
		RequestID:  h.reqID(r),
	})
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Login    string `json:"login"`
		Password string `json:"password"`
		Portal   string `json:"portal"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	loginID := strings.TrimSpace(in.Name)
	if loginID == "" {
		loginID = strings.TrimSpace(in.Login)
	}
	ip := h.clientIP(r)
	lim := h.getLimiter()
	ipKey := "ip:" + ip
	userKey := "user:" + ip + ":" + strings.ToLower(loginID)
	if !lim.allow(ipKey, 20, 5*time.Minute) || !lim.allow(userKey, 8, 5*time.Minute) {
		if h.Metrics != nil {
			h.Metrics.RecordAlert("warn", "login_rate_limited", "登录失败次数过多触发限流: "+loginID)
		}
		h.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{
				"code":       "rate_limited",
				"message":    "登录尝试过于频繁，请 5 分钟后再试",
				"request_id": h.reqID(r),
			},
		})
		return
	}
	if loginID == "" || in.Password == "" {
		lim.recordFail(ipKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "用户名或密码错误"))
		return
	}

	cust, err := h.Customers.GetByLogin(r.Context(), loginID)
	if err != nil {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "用户名或密码错误"))
		return
	}
	if err := h.Hasher.Compare(cust.PasswordHash, in.Password); err != nil {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "用户名或密码错误"))
		return
	}
	if !constantTimeLoginMatch(loginID, cust) {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "用户名或密码错误"))
		return
	}
	if cust.Status == customer.StatusFrozen {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "账号已冻结"))
		return
	}

	portal := strings.ToLower(strings.TrimSpace(in.Portal))
	switch portal {
	case "customer":
		if cust.Role == customer.RoleAdmin {
			h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "管理员账号请通过「管理员独立入口」登录"))
			return
		}
	case "admin":
		if cust.Role != customer.RoleAdmin {
			lim.recordFail(ipKey)
			lim.recordFail(userKey)
			h.recordAuthAudit(r.Context(), r, cust, "auth.admin_login_denied", map[string]any{"portal": "customer_login_endpoint", "login": loginID})
			h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "非管理员账号禁止登录管理后台"))
			return
		}
	}
	lim.clear(userKey)

	if err := h.issueSessionCookie(w, cust); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, customerDTO(cust))
}

// AdminLogin 管理员独立登录端点：严格校验二进制标识符与 admin 角色，拒绝普通客户冒领。
func (h *Handler) AdminLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	loginID := strings.TrimSpace(in.Name)
	if loginID == "" {
		loginID = strings.TrimSpace(in.Login)
	}
	ip := h.clientIP(r)
	lim := h.getLimiter()
	ipKey := "admin_ip:" + ip
	userKey := "admin_user:" + ip + ":" + strings.ToLower(loginID)
	if !lim.allow(ipKey, 15, 5*time.Minute) || !lim.allow(userKey, 6, 5*time.Minute) {
		if h.Metrics != nil {
			h.Metrics.RecordAlert("warn", "admin_login_rate_limited", "管理员登录失败次数过多触发限流: "+loginID)
		}
		h.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{
				"code":       "rate_limited",
				"message":    "管理员登录尝试过于频繁，请 5 分钟后再试",
				"request_id": h.reqID(r),
			},
		})
		return
	}
	if loginID == "" || in.Password == "" {
		lim.recordFail(ipKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "管理员账号或密码错误"))
		return
	}

	cust, err := h.Customers.GetByLogin(r.Context(), loginID)
	if err != nil {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "管理员账号或密码错误"))
		return
	}
	if err := h.Hasher.Compare(cust.PasswordHash, in.Password); err != nil {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "管理员账号或密码错误"))
		return
	}
	if !constantTimeLoginMatch(loginID, cust) {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		h.writeErr(w, r, shared.NewSafeError(shared.ErrUnauthorized, "管理员账号或密码错误"))
		return
	}
	if cust.Role != customer.RoleAdmin {
		lim.recordFail(ipKey)
		lim.recordFail(userKey)
		if h.Metrics != nil {
			h.Metrics.RecordAlert("warn", "admin_impersonation_blocked", "非管理员账号尝试登录管理员入口: "+loginID)
		}
		h.recordAuthAudit(r.Context(), r, cust, "auth.admin_login_denied", map[string]any{"login": loginID, "role": string(cust.Role)})
		h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "非管理员账号禁止登录管理后台"))
		return
	}
	if cust.Status == customer.StatusFrozen {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "账号已冻结"))
		return
	}
	lim.clear(userKey)

	if err := h.issueSessionCookie(w, cust); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.recordAuthAudit(r.Context(), r, cust, "auth.admin_login", map[string]any{"login": loginID})
	h.writeJSON(w, http.StatusOK, customerDTO(cust))
}

func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) loadOptions(ctx context.Context) ports.SystemOptions {
	opts := ports.DefaultSystemOptions()
	if h.Options != nil {
		if loaded, err := h.Options.GetOptions(ctx); err == nil {
			return loaded
		}
	}
	return opts
}

func (h *Handler) SiteInfo(w http.ResponseWriter, r *http.Request) {
	opts := h.loadOptions(r.Context())
	h.writeJSON(w, http.StatusOK, map[string]any{
		"site_name":               opts.SiteName,
		"site_notice":             opts.SiteNotice,
		"register_enabled":        opts.RegisterEnabled,
		"register_require_email":  opts.RegisterRequireEmail,
		"register_require_invite": opts.RegisterRequireInvite,
		"register_gift_micro":     opts.RegisterGiftMicro,
		"register_gift_yuan":      money.MicroYuan(opts.RegisterGiftMicro).FormatYuan(),
		"aff_enabled":             opts.AffEnabled,
		"aff_commission_permille": opts.AffCommissionPermille,
	})
}

func (h *Handler) PublicPricing(w http.ResponseWriter, r *http.Request) {
	opts := h.loadOptions(r.Context())
	groups, err := h.Groups.List(r.Context())
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	outGroups := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		if !g.IsPublic {
			continue
		}
		models := make([]map[string]any, 0, len(g.Models))
		for _, m := range g.Models {
			effIn := money.MicroYuan((m.InputMicroPerMillion * g.PriceRatioPermille) / 1000)
			effOut := money.MicroYuan((m.OutputMicroPerMillion * g.PriceRatioPermille) / 1000)
			models = append(models, map[string]any{
				"model_id":                           m.ModelID,
				"input_micro_per_million":            m.InputMicroPerMillion,
				"output_micro_per_million":           m.OutputMicroPerMillion,
				"effective_input_micro_per_million":  effIn,
				"effective_output_micro_per_million": effOut,
				"effective_input_yuan_per_million":   effIn.FormatYuan(),
				"effective_output_yuan_per_million":  effOut.FormatYuan(),
			})
		}
		outGroups = append(outGroups, map[string]any{
			"group_id":             g.ID,
			"name":                 g.Name,
			"description":          g.Description,
			"price_ratio_permille": g.PriceRatioPermille,
			"concurrency_max":      g.ConcurrencyMax,
			"default_max_tokens":   g.DefaultMaxTokens,
			"models":               models,
		})
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"site_name":               opts.SiteName,
		"aff_enabled":             opts.AffEnabled,
		"aff_commission_permille": opts.AffCommissionPermille,
		"groups":                  outGroups,
	})
}

func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name       string `json:"name"`
		Email      string `json:"email"`
		Password   string `json:"password"`
		InviteCode string `json:"invite_code"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	opts := h.loadOptions(r.Context())
	if !opts.RegisterEnabled {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrForbidden, "当前系统已关闭自助注册，请联系管理员"))
		return
	}
	ip := h.clientIP(r)
	rLim := h.getRegisterLimiter()
	regKey := "reg:" + ip
	spamKey := "reg_spam:" + ip
	spamCap := 30
	if opts.RegisterIPLimitPerHr > 0 && opts.RegisterIPLimitPerHr*6 > spamCap {
		spamCap = opts.RegisterIPLimitPerHr * 6
	}
	if (opts.RegisterIPLimitPerHr > 0 && !rLim.allow(regKey, opts.RegisterIPLimitPerHr, time.Hour)) ||
		!rLim.allow(spamKey, spamCap, time.Hour) {
		if h.Metrics != nil {
			h.Metrics.RecordAlert("warn", "register_rate_limited", "同一 IP 注册过于频繁: "+ip)
		}
		h.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{
				"code":       "rate_limited",
				"message":    "同一 IP 短期内注册过多，请稍后再试",
				"request_id": h.reqID(r),
			},
		})
		return
	}

	res, err := h.Admin.RegisterCustomer(r.Context(), admin.RegisterInput{
		Name:       in.Name,
		Email:      in.Email,
		Password:   in.Password,
		InviteCode: in.InviteCode,
		ClientIP:   ip,
		RequestID:  h.reqID(r),
	})
	if err != nil {
		rLim.recordFail(spamKey)
		h.writeErr(w, r, err)
		return
	}
	rLim.recordFail(regKey)
	rLim.recordFail(spamKey)

	if err := h.issueSessionCookie(w, res.Customer); err != nil {
		h.writeErr(w, r, err)
		return
	}
	out := customerDTO(res.Customer)
	out["gift_micro"] = res.GiftMicro
	out["gift_yuan"] = res.GiftMicro.FormatYuan()
	out["register_note"] = res.Note
	h.writeJSON(w, http.StatusCreated, out)
}

func (h *Handler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.ChangeMyPassword(r.Context(), h.actor(r, p), in.OldPassword, in.NewPassword); err != nil {
		h.writeErr(w, r, err)
		return
	}
	if refreshed, err := h.Customers.GetByID(r.Context(), p.Customer.ID); err == nil {
		_ = h.issueSessionCookie(w, refreshed)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AffInfo(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	opts := h.loadOptions(r.Context())
	invited, err := h.Customers.ListInvited(r.Context(), p.Customer.ID, 50)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	invItems := make([]map[string]any, 0, len(invited))
	for _, u := range invited {
		invItems = append(invItems, map[string]any{
			"customer_id": u.ID,
			"name":        u.Name,
			"created_at":  u.CreatedAt,
		})
	}
	ledger, _ := h.Ledger.ListLedger(r.Context(), p.Customer.ID, 100, 0)
	rewards := make([]map[string]any, 0)
	for _, it := range ledger {
		if it.Kind == "aff_reward" {
			rewards = append(rewards, ledgerDTO(it))
		}
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"aff_enabled":             opts.AffEnabled,
		"aff_commission_permille": opts.AffCommissionPermille,
		"aff_code":                p.Customer.AffCode,
		"invited_count":           p.Customer.InvitedCount,
		"aff_total_micro":         p.Customer.AffTotal,
		"aff_total_yuan":          p.Customer.AffTotal.FormatYuan(),
		"invited_users":           invItems,
		"rewards":                 rewards,
	})
}

func (h *Handler) Redeem(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		Code string `json:"code"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	res, err := h.Admin.RedeemCode(r.Context(), h.actor(r, p), in.Code)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------------------
// Customer Console (strictly scoped to Principal.Customer)
// ---------------------------------------------------------------------------

func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	h.writeJSON(w, http.StatusOK, customerDTO(p.Customer))
}

func (h *Handler) Balance(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	bal := p.Customer.Balance
	var reserved money.MicroYuan
	syncDirty := p.Customer.SyncDirty
	if h.Admission != nil {
		if rb, err := h.Admission.Balance(r.Context(), p.Customer.ID); err == nil {
			bal = rb
		}
		if res, err := h.Admission.ReservedTotal(r.Context(), p.Customer.ID); err == nil {
			reserved = res
		}
		if d, err := h.Admission.IsSyncDirty(r.Context(), p.Customer.ID); err == nil && d {
			syncDirty = true
		}
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"customer_id":    p.Customer.ID,
		"balance_micro":  bal,
		"balance_yuan":   bal.FormatYuan(),
		"reserved_micro": reserved,
		"status":         p.Customer.Status,
		"sync_dirty":     syncDirty,
	})
}

func (h *Handler) Bills(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	limit, offset := parsePage(r)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	recs, err := h.Ledger.ListBills(r.Context(), p.Customer.ID, status, limit, offset)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		items = append(items, billDTO(rec))
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) BillDetail(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	reqID := strings.TrimSpace(r.PathValue("request_id"))
	if reqID == "" {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrNotFound, "资源不存在"))
		return
	}
	rec, err := h.Ledger.GetBillByRequestID(r.Context(), p.Customer.ID, reqID)
	if err != nil {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrNotFound, "资源不存在"))
		return
	}
	h.writeJSON(w, http.StatusOK, billDTO(rec))
}

func (h *Handler) LedgerList(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	limit, offset := parsePage(r)
	items, err := h.Ledger.ListLedger(r.Context(), p.Customer.ID, limit, offset)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, ledgerDTO(it))
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// CustomerGroups 安全修复：只返回当前客户所属的分组（绝不暴露未分配分组与上游渠道）。
func (h *Handler) CustomerGroups(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	gids := append([]int64(nil), p.Customer.GroupIDs...)
	if p.Customer.GroupID > 0 && !p.Customer.BelongsToGroup(p.Customer.GroupID) {
		gids = append(gids, p.Customer.GroupID)
	}
	var groups []group.Group
	if len(gids) > 0 {
		var err error
		groups, err = h.Groups.ListByIDs(r.Context(), gids)
		if err != nil {
			h.writeErr(w, r, err)
			return
		}
	}
	out := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		out = append(out, map[string]any{
			"group_id":             g.ID,
			"name":                 g.Name,
			"description":          g.Description,
			"is_public":            g.IsPublic,
			"is_primary":           g.ID == p.Customer.GroupID,
			"price_ratio_permille": g.PriceRatioPermille,
			"concurrency_max":      g.ConcurrencyMax,
			"arrears_limit_micro":  g.ArrearsLimitMicro,
			"default_max_tokens":   g.DefaultMaxTokens,
			"models":               g.Models,
		})
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// CustomerStats 当前客户自己的统计（按日 / 按令牌 / 按模型 / 按协议，强制锁定登录态 customer_id）。
func (h *Handler) CustomerStats(w http.ResponseWriter, r *http.Request) {
	if h.Stats == nil {
		h.writeJSON(w, http.StatusOK, ports.StatsOverview{})
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	f := parseStatsFilter(r)
	f.CustomerID = p.Customer.ID // 强制锁定本人 ID
	ov, err := h.Stats.GetOverview(r.Context(), f, false)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, ov)
}

func (h *Handler) ListTokens(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	toks, err := h.Tokens.ListByCustomer(r.Context(), p.Customer.ID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(toks))
	for _, t := range toks {
		out = append(out, tokenDTO(t))
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func parseOptionalExpiry(raw *string) (*time.Time, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil, true, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			utc := t.UTC()
			return &utc, false, nil
		}
	}
	return nil, false, shared.NewParamError("expired_at", "过期时间格式无效（请使用 RFC3339 或 YYYY-MM-DD HH:MM）")
}

func (h *Handler) CreateToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		Name              string   `json:"name"`
		GroupIDs          []int64  `json:"group_ids"`
		Enabled           *bool    `json:"enabled"`
		ConcurrencyMax    int      `json:"concurrency_max"`
		ArrearsLimitMicro *int64   `json:"arrears_limit_micro"`
		QuotaLimitMicro   *int64   `json:"quota_limit_micro"`
		ExpiredAt         *string  `json:"expired_at"`
		Models            []string `json:"models"`
		AllowIPs          []string `json:"allow_ips"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	expAt, _, err := parseOptionalExpiry(in.ExpiredAt)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	arrears := int64(-1)
	if in.ArrearsLimitMicro != nil {
		arrears = *in.ArrearsLimitMicro
	}
	created, secret, err := h.Admin.CreateTokenExtended(r.Context(), admin.CreateTokenInput{
		OwnerID:           p.Customer.ID,
		Name:              in.Name,
		GroupIDs:          in.GroupIDs,
		Enabled:           in.Enabled,
		ConcurrencyMax:    in.ConcurrencyMax,
		ArrearsLimitMicro: arrears,
		QuotaLimitMicro:   in.QuotaLimitMicro,
		ExpiredAt:         expAt,
		Models:            in.Models,
		AllowIPs:          in.AllowIPs,
	}, h.actor(r, p))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, map[string]any{
		"token":  tokenDTO(created),
		"secret": secret,
	})
}

func (h *Handler) UpdateMyToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrNotFound, "令牌不存在"))
		return
	}
	var in struct {
		Name              *string  `json:"name"`
		Enabled           *bool    `json:"enabled"`
		GroupIDs          []int64  `json:"group_ids"`
		ConcurrencyMax    *int     `json:"concurrency_max"`
		ArrearsLimitMicro *int64   `json:"arrears_limit_micro"`
		QuotaLimitMicro   *int64   `json:"quota_limit_micro"`
		ExpiredAt         *string  `json:"expired_at"`
		ClearExpiry       bool     `json:"clear_expiry"`
		Models            []string `json:"models"`
		AllowIPs          []string `json:"allow_ips"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	expAt, clearExp, err := parseOptionalExpiry(in.ExpiredAt)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if in.ClearExpiry {
		clearExp = true
	}
	if err := h.Admin.UpdateTokenExtended(r.Context(), h.actor(r, p), admin.UpdateTokenInput{
		TokenID:           id,
		Name:              in.Name,
		Enabled:           in.Enabled,
		GroupIDs:          in.GroupIDs,
		ConcurrencyMax:    in.ConcurrencyMax,
		ArrearsLimitMicro: in.ArrearsLimitMicro,
		QuotaLimitMicro:   in.QuotaLimitMicro,
		ExpiredAt:         expAt,
		ClearExpiry:       clearExp,
		Models:            in.Models,
		AllowIPs:          in.AllowIPs,
	}); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) RevokeMyToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrNotFound, "令牌不存在"))
		return
	}
	if err := h.Admin.RevokeToken(r.Context(), h.actor(r, p), id); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// Admin Analytics & Fine-Grained Governance (/admin/v1/*)
// ---------------------------------------------------------------------------

func (h *Handler) AdminStatsOverview(w http.ResponseWriter, r *http.Request) {
	if h.Stats == nil {
		h.writeJSON(w, http.StatusOK, ports.StatsOverview{})
		return
	}
	f := parseStatsFilter(r)
	ov, err := h.Stats.GetOverview(r.Context(), f, true)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, ov)
}

func (h *Handler) AdminSearchBills(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, offset := parsePage(r)
	f := ports.BillFilter{
		CustomerID: parseInt64Query(q.Get("customer_id")),
		GroupID:    parseInt64Query(q.Get("group_id")),
		ChannelID:  parseInt64Query(q.Get("channel_id")),
		TokenID:    parseInt64Query(q.Get("token_id")),
		Model:      strings.TrimSpace(q.Get("model")),
		Protocol:   strings.TrimSpace(q.Get("protocol")),
		Status:     strings.TrimSpace(q.Get("status")),
		RequestID:  strings.TrimSpace(q.Get("request_id")),
		Limit:      limit,
		Offset:     offset,
	}
	recs, err := h.Ledger.SearchBills(r.Context(), f)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		m := billDTO(rec)
		m["customer_id"] = rec.CustomerID
		m["token_id"] = rec.TokenID
		m["channel_id"] = rec.ChannelID
		items = append(items, m)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) AdminListCustomers(w http.ResponseWriter, r *http.Request) {
	list, err := h.Customers.List(r.Context())
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	search := strings.ToLower(strings.TrimSpace(q.Get("search")))
	statusFilter := strings.TrimSpace(q.Get("status"))
	groupFilter := parseInt64Query(q.Get("group_id"))

	groupNames := make(map[int64]string)
	if grps, gErr := h.Groups.List(r.Context()); gErr == nil {
		for _, g := range grps {
			groupNames[g.ID] = g.Name
		}
	}
	custStats := make(map[int64]ports.CustomerStat)
	if h.Stats != nil {
		if ov, sErr := h.Stats.GetOverview(r.Context(), ports.StatsFilter{
			From: time.Now().UTC().AddDate(0, 0, -30),
			To:   time.Now().UTC().Add(time.Minute),
		}, true); sErr == nil {
			for _, cs := range ov.ByCustomer {
				custStats[cs.CustomerID] = cs
			}
		}
	}

	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		if search != "" && !strings.Contains(strings.ToLower(c.Name), search) && !strings.Contains(strings.ToLower(c.Email), search) && !strings.Contains(strings.ToLower(c.Note), search) {
			continue
		}
		if statusFilter != "" && string(c.Status) != statusFilter {
			continue
		}
		if groupFilter > 0 && !c.BelongsToGroup(groupFilter) {
			continue
		}
		dto := customerDTO(c)
		names := make([]string, 0, len(c.GroupIDs))
		for _, gid := range c.GroupIDs {
			if n, ok := groupNames[gid]; ok {
				names = append(names, n)
			}
		}
		dto["group_names"] = names
		if cs, ok := custStats[c.ID]; ok {
			dto["token_count"] = cs.TokenCount
			dto["calls_30d"] = cs.TotalCalls
			dto["spend_30d_micro"] = cs.ActualMicro
			dto["spend_30d_yuan"] = cs.ActualYuan
			dto["input_tokens_30d"] = cs.InputTokens
			dto["output_tokens_30d"] = cs.OutputTokens
			dto["last_call_at"] = cs.LastCallAt
		}
		out = append(out, dto)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *Handler) AdminCustomerDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	cust, err := h.Customers.GetByID(r.Context(), id)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	var groups []group.Group
	if len(cust.GroupIDs) > 0 {
		groups, _ = h.Groups.ListByIDs(r.Context(), cust.GroupIDs)
	}
	toks, _ := h.Tokens.ListByCustomer(r.Context(), id)
	bills, _ := h.Ledger.ListBills(r.Context(), id, "", 30, 0)
	ledger, _ := h.Ledger.ListLedger(r.Context(), id, 30, 0)

	var stats ports.StatsOverview
	if h.Stats != nil {
		stats, _ = h.Stats.GetOverview(r.Context(), ports.StatsFilter{
			From:       time.Now().UTC().AddDate(0, 0, -30),
			To:         time.Now().UTC().Add(time.Minute),
			CustomerID: id,
		}, false)
	}

	var redisBal = cust.Balance
	var reserved money.MicroYuan
	if h.Admission != nil {
		if rb, err := h.Admission.Balance(r.Context(), id); err == nil {
			redisBal = rb
		}
		if res, err := h.Admission.ReservedTotal(r.Context(), id); err == nil {
			reserved = res
		}
	}

	tokDTOs := make([]map[string]any, 0, len(toks))
	for _, t := range toks {
		tokDTOs = append(tokDTOs, tokenDTO(t))
	}
	billDTOs := make([]map[string]any, 0, len(bills))
	for _, b := range bills {
		billDTOs = append(billDTOs, billDTO(b))
	}
	ledgerDTOs := make([]map[string]any, 0, len(ledger))
	for _, l := range ledger {
		ledgerDTOs = append(ledgerDTOs, ledgerDTO(l))
	}
	grpDTOs := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		grpDTOs = append(grpDTOs, map[string]any{
			"group_id":             g.ID,
			"name":                 g.Name,
			"is_primary":           g.ID == cust.GroupID,
			"price_ratio_permille": g.PriceRatioPermille,
		})
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"customer":       customerDTO(cust),
		"redis_balance":  redisBal,
		"reserved_micro": reserved,
		"groups":         grpDTOs,
		"tokens":         tokDTOs,
		"recent_bills":   billDTOs,
		"recent_ledger":  ledgerDTOs,
		"stats_30d":      stats,
	})
}

func (h *Handler) AdminCreateCustomer(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		Name     string        `json:"name"`
		Email    string        `json:"email"`
		Password string        `json:"password"`
		Role     customer.Role `json:"role"`
		GroupID  int64         `json:"group_id"`
		GroupIDs []int64       `json:"group_ids"`
		Note     string        `json:"note"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	c, err := h.Admin.CreateCustomer(r.Context(), h.actor(r, p), admin.CreateCustomerInput{
		Name:     in.Name,
		Email:    in.Email,
		Password: in.Password,
		Role:     in.Role,
		GroupID:  in.GroupID,
		GroupIDs: in.GroupIDs,
		Note:     in.Note,
	})
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, customerDTO(c))
}

func (h *Handler) AdminUpdateCustomer(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	var in struct {
		Note  string  `json:"note"`
		Email *string `json:"email"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.UpdateCustomerProfile(r.Context(), h.actor(r, p), id, in.Note, in.Email); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminSetCustomerGroups(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	var in struct {
		GroupIDs       []int64 `json:"group_ids"`
		PrimaryGroupID int64   `json:"primary_group_id"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.SetCustomerGroups(r.Context(), h.actor(r, p), id, in.GroupIDs, in.PrimaryGroupID); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminBatchGroup(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		CustomerIDs []int64 `json:"customer_ids"`
		GroupID     int64   `json:"group_id"`
		Mode        string  `json:"mode"` // replace|add|remove
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	updated, err := h.Admin.BatchAssignGroup(r.Context(), h.actor(r, p), in.CustomerIDs, in.GroupID, in.Mode)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"updated": updated})
}

func (h *Handler) AdminResetCustomerPassword(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.ResetCustomerPassword(r.Context(), h.actor(r, p), id, in.Password); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminCreateCustomerToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	var in struct {
		Name              string   `json:"name"`
		GroupIDs          []int64  `json:"group_ids"`
		Enabled           *bool    `json:"enabled"`
		ConcurrencyMax    int      `json:"concurrency_max"`
		ArrearsLimitMicro *int64   `json:"arrears_limit_micro"`
		QuotaLimitMicro   *int64   `json:"quota_limit_micro"`
		ExpiredAt         *string  `json:"expired_at"`
		Models            []string `json:"models"`
		AllowIPs          []string `json:"allow_ips"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	expAt, _, err := parseOptionalExpiry(in.ExpiredAt)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	arrears := int64(-1)
	if in.ArrearsLimitMicro != nil {
		arrears = *in.ArrearsLimitMicro
	}
	created, secret, err := h.Admin.CreateTokenExtended(r.Context(), admin.CreateTokenInput{
		OwnerID:           id,
		Name:              in.Name,
		GroupIDs:          in.GroupIDs,
		Enabled:           in.Enabled,
		ConcurrencyMax:    in.ConcurrencyMax,
		ArrearsLimitMicro: arrears,
		QuotaLimitMicro:   in.QuotaLimitMicro,
		ExpiredAt:         expAt,
		Models:            in.Models,
		AllowIPs:          in.AllowIPs,
	}, h.actor(r, p))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, map[string]any{"token": tokenDTO(created), "secret": secret})
}

func (h *Handler) AdminUpdateToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的令牌 ID"))
		return
	}
	var in struct {
		Name              *string  `json:"name"`
		Enabled           *bool    `json:"enabled"`
		GroupIDs          []int64  `json:"group_ids"`
		ConcurrencyMax    *int     `json:"concurrency_max"`
		ArrearsLimitMicro *int64   `json:"arrears_limit_micro"`
		QuotaLimitMicro   *int64   `json:"quota_limit_micro"`
		ExpiredAt         *string  `json:"expired_at"`
		ClearExpiry       bool     `json:"clear_expiry"`
		Models            []string `json:"models"`
		AllowIPs          []string `json:"allow_ips"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	expAt, clearExp, err := parseOptionalExpiry(in.ExpiredAt)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if in.ClearExpiry {
		clearExp = true
	}
	if err := h.Admin.UpdateTokenExtended(r.Context(), h.actor(r, p), admin.UpdateTokenInput{
		TokenID:           id,
		Name:              in.Name,
		Enabled:           in.Enabled,
		GroupIDs:          in.GroupIDs,
		ConcurrencyMax:    in.ConcurrencyMax,
		ArrearsLimitMicro: in.ArrearsLimitMicro,
		QuotaLimitMicro:   in.QuotaLimitMicro,
		ExpiredAt:         expAt,
		ClearExpiry:       clearExp,
		Models:            in.Models,
		AllowIPs:          in.AllowIPs,
	}); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminSetCustomerStatus(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	var in struct {
		Status customer.Status `json:"status"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.SetCustomerStatus(r.Context(), h.actor(r, p), id, in.Status); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminRecharge(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	var in struct {
		AmountMicro int64  `json:"amount_micro"`
		AmountYuan  string `json:"amount_yuan"`
		Kind        string `json:"kind"`
		Note        string `json:"note"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	amt := money.MicroYuan(in.AmountMicro)
	if amt == 0 && strings.TrimSpace(in.AmountYuan) != "" {
		parsed, pErr := money.ParseYuan(in.AmountYuan)
		if pErr != nil {
			h.writeErr(w, r, shared.NewParamError("amount_yuan", pErr.Error()))
			return
		}
		amt = parsed
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "recharge"
	}
	after, err := h.Recharger.Credit(r.Context(), id, amt, kind, in.Note, p.Customer.ID, h.clientIP(r), h.reqID(r))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"customer_id":         id,
		"balance_after_micro": after,
		"balance_after_yuan":  after.FormatYuan(),
	})
}

func (h *Handler) AdminRebuildBalance(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的客户 ID"))
		return
	}
	bal, err := h.Recharger.RebuildBalance(r.Context(), id, p.Customer.ID, h.clientIP(r), h.reqID(r))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"customer_id":   id,
		"balance_micro": bal,
		"balance_yuan":  bal.FormatYuan(),
	})
}

func (h *Handler) AdminListGroups(w http.ResponseWriter, r *http.Request) {
	list, err := h.Groups.List(r.Context())
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	grpStats := make(map[int64]ports.GroupStat)
	if h.Stats != nil {
		if ov, sErr := h.Stats.GetOverview(r.Context(), ports.StatsFilter{
			From: time.Now().UTC().AddDate(0, 0, -30),
			To:   time.Now().UTC().Add(time.Minute),
		}, true); sErr == nil {
			for _, gs := range ov.ByGroup {
				grpStats[gs.GroupID] = gs
			}
		}
	}
	out := make([]map[string]any, 0, len(list))
	for _, g := range list {
		memberIDs, _ := h.Customers.ListCustomerIDsByGroup(r.Context(), g.ID)
		item := map[string]any{
			"group_id":             g.ID,
			"name":                 g.Name,
			"description":          g.Description,
			"is_public":            g.IsPublic,
			"price_ratio_permille": g.PriceRatioPermille,
			"concurrency_max":      g.ConcurrencyMax,
			"arrears_limit_micro":  g.ArrearsLimitMicro,
			"default_max_tokens":   g.DefaultMaxTokens,
			"models":               g.Models,
			"channel_ids":          g.ChannelIDs,
			"member_count":         len(memberIDs),
			"member_ids":           memberIDs,
		}
		if gs, ok := grpStats[g.ID]; ok {
			item["calls_30d"] = gs.TotalCalls
			item["spend_30d_micro"] = gs.ActualMicro
			item["spend_30d_yuan"] = gs.ActualYuan
			item["avg_first_byte_ms"] = gs.AvgFirstByteMS
		}
		out = append(out, item)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *Handler) AdminGroupDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的分组 ID"))
		return
	}
	g, err := h.Groups.GetByID(r.Context(), id)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	memberIDs, _ := h.Customers.ListCustomerIDsByGroup(r.Context(), id)
	allCusts, _ := h.Customers.List(r.Context())
	memberSet := make(map[int64]bool, len(memberIDs))
	for _, cid := range memberIDs {
		memberSet[cid] = true
	}
	var members []map[string]any
	for _, c := range allCusts {
		if memberSet[c.ID] {
			members = append(members, customerDTO(c))
		}
	}
	var channels []map[string]any
	if len(g.ChannelIDs) > 0 {
		chs, _ := h.Channels.ListByIDs(r.Context(), g.ChannelIDs)
		for _, ch := range chs {
			channels = append(channels, channelDTO(ch))
		}
	}
	var stats ports.StatsOverview
	if h.Stats != nil {
		stats, _ = h.Stats.GetOverview(r.Context(), ports.StatsFilter{
			From:    time.Now().UTC().AddDate(0, 0, -30),
			To:      time.Now().UTC().Add(time.Minute),
			GroupID: id,
		}, true)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"group": map[string]any{
			"group_id":             g.ID,
			"name":                 g.Name,
			"description":          g.Description,
			"is_public":            g.IsPublic,
			"price_ratio_permille": g.PriceRatioPermille,
			"concurrency_max":      g.ConcurrencyMax,
			"arrears_limit_micro":  g.ArrearsLimitMicro,
			"default_max_tokens":   g.DefaultMaxTokens,
			"models":               g.Models,
			"channel_ids":          g.ChannelIDs,
		},
		"members":   members,
		"channels":  channels,
		"stats_30d": stats,
	})
}

func (h *Handler) AdminCreateGroup(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		Name               string `json:"name"`
		Description        string `json:"description"`
		IsPublic           *bool  `json:"is_public"`
		PriceRatioPermille int64  `json:"price_ratio_permille"`
		ConcurrencyMax     int    `json:"concurrency_max"`
		ArrearsLimitMicro  int64  `json:"arrears_limit_micro"`
		DefaultMaxTokens   int    `json:"default_max_tokens"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	isPublic := true
	if in.IsPublic != nil {
		isPublic = *in.IsPublic
	}
	g, err := h.Admin.CreateGroup(r.Context(), h.actor(r, p), group.Group{
		Name:               in.Name,
		Description:        in.Description,
		IsPublic:           isPublic,
		PriceRatioPermille: in.PriceRatioPermille,
		ConcurrencyMax:     in.ConcurrencyMax,
		ArrearsLimitMicro:  in.ArrearsLimitMicro,
		DefaultMaxTokens:   in.DefaultMaxTokens,
	})
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, g)
}

func (h *Handler) AdminUpdateGroup(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的分组 ID"))
		return
	}
	var in struct {
		Name               string `json:"name"`
		Description        string `json:"description"`
		IsPublic           *bool  `json:"is_public"`
		PriceRatioPermille int64  `json:"price_ratio_permille"`
		ConcurrencyMax     int    `json:"concurrency_max"`
		ArrearsLimitMicro  int64  `json:"arrears_limit_micro"`
		DefaultMaxTokens   int    `json:"default_max_tokens"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	isPublic := true
	if in.IsPublic != nil {
		isPublic = *in.IsPublic
	} else if cur, gErr := h.Groups.GetByID(r.Context(), id); gErr == nil {
		isPublic = cur.IsPublic
	}
	err = h.Admin.UpdateGroup(r.Context(), h.actor(r, p), group.Group{
		ID:                 id,
		Name:               in.Name,
		Description:        in.Description,
		IsPublic:           isPublic,
		PriceRatioPermille: in.PriceRatioPermille,
		ConcurrencyMax:     in.ConcurrencyMax,
		ArrearsLimitMicro:  in.ArrearsLimitMicro,
		DefaultMaxTokens:   in.DefaultMaxTokens,
	})
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminReplaceGroupModels(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的分组 ID"))
		return
	}
	var in struct {
		Models []group.ModelRate `json:"models"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.ReplaceGroupModels(r.Context(), h.actor(r, p), id, in.Models); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminReplaceGroupChannels(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的分组 ID"))
		return
	}
	var in struct {
		ChannelIDs []int64 `json:"channel_ids"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.ReplaceGroupChannels(r.Context(), h.actor(r, p), id, in.ChannelIDs); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminSetGroupMembers(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的分组 ID"))
		return
	}
	var in struct {
		CustomerIDs []int64 `json:"customer_ids"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	affected, err := h.Admin.SetGroupMembers(r.Context(), h.actor(r, p), id, in.CustomerIDs)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"affected": affected})
}

func (h *Handler) AdminListChannels(w http.ResponseWriter, r *http.Request) {
	list, err := h.Channels.List(r.Context())
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, ch := range list {
		out = append(out, channelDTO(ch))
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *Handler) AdminCreateChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		Name          string            `json:"name"`
		Protocol      channel.Protocol  `json:"protocol"`
		BaseURL       string            `json:"base_url"`
		APIKey        string            `json:"api_key"`
		Models        []string          `json:"models"`
		Weight        int               `json:"weight"`
		ModelMapping  map[string]string `json:"model_mapping"`
		SupportsUsage bool              `json:"supports_usage"`
		Priority      int               `json:"priority"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	ch, err := h.Admin.CreateChannel(r.Context(), h.actor(r, p), admin.CreateChannelInput{
		Name:          in.Name,
		Protocol:      in.Protocol,
		BaseURL:       in.BaseURL,
		APIKey:        in.APIKey,
		Models:        in.Models,
		Weight:        in.Weight,
		ModelMapping:  in.ModelMapping,
		SupportsUsage: in.SupportsUsage,
		Priority:      in.Priority,
	})
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, channelDTO(ch))
}

func (h *Handler) AdminUpdateChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的渠道 ID"))
		return
	}
	var in struct {
		Name          string            `json:"name"`
		BaseURL       string            `json:"base_url"`
		Models        []string          `json:"models"`
		Weight        int               `json:"weight"`
		ModelMapping  map[string]string `json:"model_mapping"`
		SupportsUsage bool              `json:"supports_usage"`
		Priority      int               `json:"priority"`
		AdminPassword string            `json:"admin_password"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	err = h.Admin.UpdateChannel(r.Context(), h.actor(r, p), channel.Channel{
		ID:            id,
		Name:          in.Name,
		BaseURL:       in.BaseURL,
		Models:        in.Models,
		Weight:        in.Weight,
		ModelMapping:  in.ModelMapping,
		SupportsUsage: in.SupportsUsage,
		Priority:      in.Priority,
	}, in.AdminPassword)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminProbeChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的渠道 ID"))
		return
	}
	ok, detail, err := h.Admin.ProbeChannel(r.Context(), h.actor(r, p), id)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"healthy": ok, "detail": detail})
}

func (h *Handler) AdminTestChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的渠道 ID"))
		return
	}
	var in struct {
		Model string `json:"model"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	}
	res, err := h.Admin.TestChannelModel(r.Context(), h.actor(r, p), id, in.Model)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, res)
}

func (h *Handler) AdminGetOptions(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	opts, err := h.Admin.GetOptions(r.Context(), h.actor(r, p))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, opts)
}

func (h *Handler) AdminUpdateOptions(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	cur, err := h.Admin.GetOptions(r.Context(), h.actor(r, p))
	if err != nil {
		cur = ports.DefaultSystemOptions()
	}
	if !h.decodeJSON(w, r, &cur) {
		return
	}
	if err := h.Admin.UpdateOptions(r.Context(), h.actor(r, p), cur); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, cur)
}

func (h *Handler) AdminListRedemptions(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	limit, offset := parsePage(r)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	items, err := h.Admin.ListRedemptions(r.Context(), h.actor(r, p), status, limit, offset)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) AdminGenerateRedemptions(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		Name        string `json:"name"`
		Count       int    `json:"count"`
		AmountMicro int64  `json:"amount_micro"`
		AmountYuan  string `json:"amount_yuan"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	amt := money.MicroYuan(in.AmountMicro)
	if amt <= 0 && strings.TrimSpace(in.AmountYuan) != "" {
		parsed, pErr := money.ParseYuan(in.AmountYuan)
		if pErr != nil {
			h.writeErr(w, r, shared.NewParamError("amount_yuan", pErr.Error()))
			return
		}
		amt = parsed
	}
	if in.Count <= 0 {
		in.Count = 1
	}
	items, err := h.Admin.GenerateRedemptions(r.Context(), h.actor(r, p), in.Name, in.Count, amt)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusCreated, map[string]any{"items": items})
}

func (h *Handler) AdminDisableRedemption(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的兑换码 ID"))
		return
	}
	if err := h.Admin.DisableRedemption(r.Context(), h.actor(r, p), id); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminSetChannelHealth(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的渠道 ID"))
		return
	}
	var in struct {
		Healthy bool `json:"healthy"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.SetChannelHealth(r.Context(), h.actor(r, p), id, in.Healthy); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminRotateChannelKey(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的渠道 ID"))
		return
	}
	var in struct {
		APIKey        string `json:"api_key"`
		AdminPassword string `json:"admin_password"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	if err := h.Admin.RotateChannelKey(r.Context(), h.actor(r, p), id, in.APIKey, in.AdminPassword); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminRevokeToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		h.writeErr(w, r, shared.NewSafeError(shared.ErrInvalidRequest, "无效的令牌 ID"))
		return
	}
	if err := h.Admin.RevokeToken(r.Context(), h.actor(r, p), id); err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) AdminRotateMasterKey(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var in struct {
		AdminPassword string `json:"admin_password"`
	}
	if !h.decodeJSON(w, r, &in) {
		return
	}
	ver, count, err := h.Admin.RotateMasterKey(r.Context(), h.actor(r, p), in.AdminPassword)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"new_version":      ver,
		"reencrypted_rows": count,
	})
}

func (h *Handler) AdminAuditLogs(w http.ResponseWriter, r *http.Request) {
	limit, offset := parsePage(r)
	items, err := h.Audit.List(r.Context(), limit, offset)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) AdminSystemStatus(w http.ResponseWriter, r *http.Request) {
	var qCount int
	if h.Queue != nil {
		qCount = h.Queue.Count()
	}
	var paused bool
	if h.Admission != nil {
		paused, _ = h.Admission.IsGlobalPaused(r.Context())
	}
	var defCount int64
	if h.Ledger != nil {
		defCount, _ = h.Ledger.DefaultPartitionCount(r.Context())
	}
	var metrics map[string]int64
	var alerts []observability.Alert
	if h.Metrics != nil {
		metrics = h.Metrics.Snapshot()
		alerts = h.Metrics.RecentAlerts()
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"pending_queue_count":     qCount,
		"global_admission_paused": paused,
		"default_partition_rows":  defCount,
		"metrics":                 metrics,
		"alerts":                  alerts,
	})
}

// ---------------------------------------------------------------------------
// DTO & query helpers
// ---------------------------------------------------------------------------

func customerDTO(c customer.Customer) map[string]any {
	return map[string]any{
		"customer_id":     c.ID,
		"name":            c.Name,
		"email":           c.Email,
		"role":            c.Role,
		"balance_micro":   c.Balance,
		"balance_yuan":    c.Balance.FormatYuan(),
		"group_id":        c.GroupID,
		"group_ids":       c.GroupIDs,
		"note":            c.Note,
		"status":          c.Status,
		"sync_dirty":      c.SyncDirty,
		"aff_code":        c.AffCode,
		"aff_total_micro": c.AffTotal,
		"aff_total_yuan":  c.AffTotal.FormatYuan(),
		"invited_count":   c.InvitedCount,
		"created_at":      c.CreatedAt,
	}
}

func tokenDTO(t token.Token) map[string]any {
	return map[string]any{
		"token_id":            t.ID,
		"customer_id":         t.CustomerID,
		"name":                t.Name,
		"prefix":              t.Prefix,
		"enabled":             t.Enabled,
		"group_ids":           t.GroupIDs,
		"concurrency_max":     t.ConcurrencyMax,
		"arrears_limit_micro": t.ArrearsLimitMicro,
		"quota_limit_micro":   t.QuotaLimitMicro,
		"used_micro":          t.UsedMicro,
		"used_yuan":           t.UsedMicro.FormatYuan(),
		"remain_quota_micro":  t.RemainingQuota(),
		"expired_at":          t.ExpiredAt,
		"models":              t.Models,
		"allow_ips":           t.AllowIPs,
		"revoked":             t.Revoked,
		"revoked_at":          t.RevokedAt,
		"last_used_at":        t.LastUsedAt,
		"created_at":          t.CreatedAt,
	}
}

func billDTO(rec ports.CallRecord) map[string]any {
	return map[string]any{
		"request_id":      rec.RequestID,
		"protocol":        rec.Protocol,
		"model":           rec.Model,
		"group_id":        rec.GroupID,
		"estimated_micro": rec.EstimatedMicro,
		"actual_micro":    rec.ActualMicro,
		"actual_yuan":     rec.ActualMicro.FormatYuan(),
		"input_tokens":    rec.InputTokens,
		"output_tokens":   rec.OutputTokens,
		"is_estimated":    rec.IsEstimated,
		"client_ip":       rec.ClientIP,
		"status":          rec.Status,
		"error_code":      rec.ErrorCode,
		"first_byte_ms":   rec.FirstByteMS,
		"created_at":      rec.CreatedAt,
		"finished_at":     rec.FinishedAt,
	}
}

func ledgerDTO(it ports.LedgerItem) map[string]any {
	return map[string]any{
		"ledger_id":           it.ID,
		"request_id":          it.RequestID,
		"kind":                it.Kind,
		"amount_micro":        it.Amount,
		"amount_yuan":         it.Amount.FormatYuan(),
		"balance_after_micro": it.BalanceAfter,
		"balance_after_yuan":  it.BalanceAfter.FormatYuan(),
		"is_estimated":        it.IsEstimated,
		"note":                it.Note,
		"created_at":          it.CreatedAt,
	}
}

func channelDTO(ch channel.Channel) map[string]any {
	return map[string]any{
		"channel_id":           ch.ID,
		"name":                 ch.Name,
		"protocol":             ch.Protocol,
		"base_url":             ch.BaseURL,
		"key_version":          ch.KeyVersion,
		"supports_usage":       ch.SupportsUsage,
		"healthy":              ch.Healthy,
		"priority":             ch.Priority,
		"weight":               ch.EffectiveWeight(),
		"model_mapping":        ch.ModelMapping,
		"consecutive_failures": ch.ConsecutiveFailures,
		"cooldown_until":       ch.CooldownUntil,
		"models":               ch.Models,
	}
}

func parsePage(r *http.Request) (limit, offset int) {
	limit = 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 && v <= 200 {
			limit = v
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if v, err := strconv.Atoi(o); err == nil && v >= 0 {
			offset = v
		}
	}
	return limit, offset
}

func parseInt64Query(raw string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func parseStatsFilter(r *http.Request) ports.StatsFilter {
	q := r.URL.Query()
	days := 30
	if d, err := strconv.Atoi(q.Get("days")); err == nil && d > 0 && d <= 365 {
		days = d
	}
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -days)
	to := now.Add(time.Minute)
	if fs := strings.TrimSpace(q.Get("from")); fs != "" {
		if t, err := time.Parse(time.RFC3339, fs); err == nil {
			from = t
		}
	}
	if ts := strings.TrimSpace(q.Get("to")); ts != "" {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			to = t
		}
	}
	return ports.StatsFilter{
		From:       from,
		To:         to,
		CustomerID: parseInt64Query(q.Get("customer_id")),
		GroupID:    parseInt64Query(q.Get("group_id")),
		ChannelID:  parseInt64Query(q.Get("channel_id")),
		TokenID:    parseInt64Query(q.Get("token_id")),
		Model:      strings.TrimSpace(q.Get("model")),
		Protocol:   strings.TrimSpace(q.Get("protocol")),
	}
}
