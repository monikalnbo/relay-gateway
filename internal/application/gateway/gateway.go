package gateway

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/application/settlement"
	"github.com/monikalnbo/relay-gateway/internal/domain/billing"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
	"github.com/monikalnbo/relay-gateway/internal/observability"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Gateway 一次协议调用全流程编排：
// 鉴权(C1+单令牌白名单/有效期/额度) → 元数据提取/归属校验(B1) → 选分组(含客户归属校验)/费率/预估(A1)
// → Redis 原子准入(A1/A2/A3+令牌配额租约) → 协议转换 → 选渠道(权重+优先级+熔断D3) → 模型映射 → 跨协议 SSE 翻译
// → 结算(先PG后Redis, 独立上下文, A4) → 释放占位。
type Gateway struct {
	Customers      ports.CustomerRepository
	Tokens         ports.TokenRepository
	Groups         ports.GroupRepository
	Channels       ports.ChannelRepository
	ResponseRoutes ports.ResponseRouteRepository
	Ledger         ports.LedgerRepository
	Admission      ports.Admission
	Upstream       ports.Upstream
	Settler        *settlement.Settler
	Converter      protocol.Converter
	IDGen          ports.IDGenerator
	Metrics        *observability.Metrics
	Logger         ports.Logger

	TokenCacheTTL       time.Duration
	DefaultMaxTokens    int
	DisconnectBytesPTok int64
	CircuitThreshold    int
	CircuitCooldown     time.Duration
}

// AuthContext 已通过 API Key 鉴权的下游身份。
type AuthContext struct {
	Customer customer.Customer
	Token    token.Token
}

// HandleRequest 下游协议调用输入。
type HandleRequest struct {
	RequestID  requestid.ID
	APIKey     string
	Kind       protocol.Kind
	ModelHint  string // 用于 Gemini URL 路径携带的模型名
	StreamHint bool   // 用于 Gemini :streamGenerateContent URL 路径标记流式
	Payload    []byte
	ClientIP   string
	OnRawEvent func(raw []byte) error // 流式写回客户端（已按入口协议转换）
}

// HandleResponse 下游非流式调用结果。
type HandleResponse struct {
	RequestID requestid.ID
	Stream    bool
	Body      []byte
	CostMicro money.MicroYuan
	Usage     billing.Usage
	Estimated bool
}

// TokenPrefixFromSecret 提取令牌定位前缀（格式：sk-rg-<12hex>-<secret>）。
func TokenPrefixFromSecret(secret string) string {
	secret = strings.TrimSpace(secret)
	const pfx = "sk-rg-"
	if !strings.HasPrefix(secret, pfx) {
		return ""
	}
	rest := secret[len(pfx):]
	idx := strings.IndexByte(rest, '-')
	if idx <= 0 {
		return ""
	}
	return pfx + rest[:idx]
}

// AuthenticateAPIKey C1 零窗口鉴权：校验 Redis 缓存 + customer_version；
// 吊销/禁用/过期/冻结/改分组时缓存已同步失效，失败一律回源 PG 复核，绝不依赖 TTL。
func (g *Gateway) AuthenticateAPIKey(ctx context.Context, rawKey string) (AuthContext, error) {
	prefix := TokenPrefixFromSecret(rawKey)
	if prefix == "" {
		return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "无效的 API 令牌格式")
	}
	wantHash := token.HashSecret(strings.TrimSpace(rawKey))
	now := time.Now().UTC()

	if g.Admission != nil {
		if entry, ok, err := g.Admission.GetTokenCache(ctx, prefix); err == nil && ok {
			curVer, verOK, _ := g.Admission.GetCustomerVersion(ctx, entry.CustomerID)
			if verOK && curVer == entry.CustomerVersion {
				if entry.Revoked {
					return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "令牌已吊销")
				}
				if !entry.Enabled {
					return AuthContext{}, shared.NewSafeError(shared.ErrForbidden, "令牌已禁用")
				}
				if entry.ExpiredAt != nil && !now.Before(*entry.ExpiredAt) {
					return AuthContext{}, shared.NewSafeError(shared.ErrForbidden, "令牌已过期")
				}
				if entry.CustomerStatus == string(customer.StatusFrozen) {
					return AuthContext{}, shared.NewSafeError(shared.ErrForbidden, "账号已冻结")
				}
				if subtle.ConstantTimeCompare([]byte(entry.Hash), []byte(wantHash)) != 1 {
					return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "API 令牌无效")
				}
				return AuthContext{
					Customer: customer.Customer{
						ID:           entry.CustomerID,
						GroupIDs:     entry.CustomerGroupIDs,
						Status:       customer.Status(entry.CustomerStatus),
						TokenVersion: entry.CustomerVersion,
					},
					Token: token.Token{
						ID:                entry.TokenID,
						CustomerID:        entry.CustomerID,
						Prefix:            prefix,
						Hash:              entry.Hash,
						Enabled:           entry.Enabled,
						GroupIDs:          entry.GroupIDs,
						ConcurrencyMax:    entry.ConcurrencyMax,
						ArrearsLimitMicro: entry.ArrearsLimitMicro,
						QuotaLimitMicro:   entry.QuotaLimitMicro,
						UsedMicro:         entry.UsedMicro,
						ExpiredAt:         entry.ExpiredAt,
						Models:            entry.Models,
						AllowIPs:          entry.AllowIPs,
						Revoked:           entry.Revoked,
					},
				}, nil
			}
			_ = g.Admission.InvalidateToken(ctx, prefix)
		}
	}

	tok, err := g.Tokens.GetByPrefix(ctx, prefix)
	if err != nil {
		return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "API 令牌无效")
	}
	if tok.Revoked {
		return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "令牌已吊销")
	}
	if !tok.Enabled {
		return AuthContext{}, shared.NewSafeError(shared.ErrForbidden, "令牌已禁用")
	}
	if tok.IsExpired(now) {
		return AuthContext{}, shared.NewSafeError(shared.ErrForbidden, "令牌已过期")
	}
	if subtle.ConstantTimeCompare([]byte(tok.Hash), []byte(wantHash)) != 1 {
		return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "API 令牌无效")
	}
	cust, err := g.Customers.GetByID(ctx, tok.CustomerID)
	if err != nil {
		return AuthContext{}, shared.NewSafeError(shared.ErrUnauthorized, "账号不可用")
	}
	if cust.Status == customer.StatusFrozen {
		return AuthContext{}, shared.NewSafeError(shared.ErrForbidden, "账号已冻结")
	}

	if g.Admission != nil {
		ttl := g.TokenCacheTTL
		if ttl <= 0 {
			ttl = 60 * time.Second
		}
		custGids := append([]int64(nil), cust.GroupIDs...)
		if cust.GroupID > 0 && !cust.BelongsToGroup(cust.GroupID) {
			custGids = append(custGids, cust.GroupID)
		}
		if cust.GroupID > 0 && len(custGids) == 0 {
			custGids = []int64{cust.GroupID}
		}
		_ = g.Admission.SetCustomerVersion(ctx, cust.ID, cust.TokenVersion)
		_ = g.Admission.SetTokenCache(ctx, prefix, ports.TokenCacheEntry{
			TokenID:           tok.ID,
			CustomerID:        cust.ID,
			Hash:              tok.Hash,
			Enabled:           tok.Enabled,
			GroupIDs:          tok.GroupIDs,
			CustomerGroupIDs:  custGids,
			ConcurrencyMax:    tok.ConcurrencyMax,
			ArrearsLimitMicro: tok.ArrearsLimitMicro,
			QuotaLimitMicro:   tok.QuotaLimitMicro,
			UsedMicro:         tok.UsedMicro,
			ExpiredAt:         tok.ExpiredAt,
			Models:            tok.Models,
			AllowIPs:          tok.AllowIPs,
			Revoked:           tok.Revoked,
			CustomerStatus:    string(cust.Status),
			CustomerVersion:   cust.TokenVersion,
		}, ttl)
	}
	return AuthContext{Customer: cust, Token: tok}, nil
}

// ListAuthorizedModels 供 GET /v1/models 返回当前 API Key 有权调用的模型清单。
func (g *Gateway) ListAuthorizedModels(ctx context.Context, rawKey, clientIP string) ([]string, error) {
	auth, err := g.AuthenticateAPIKey(ctx, rawKey)
	if err != nil {
		return nil, err
	}
	if !auth.Token.AllowsIP(clientIP) {
		return nil, shared.NewSafeError(shared.ErrForbidden, "当前来源 IP 不在令牌白名单内")
	}
	var allowedIDs []int64
	for _, gid := range auth.Token.GroupIDs {
		if auth.Customer.BelongsToGroup(gid) {
			allowedIDs = append(allowedIDs, gid)
		}
	}
	if len(allowedIDs) == 0 {
		return nil, nil
	}
	groups, err := g.Groups.ListByIDs(ctx, allowedIDs)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var models []string
	for _, grp := range groups {
		for _, mr := range grp.Models {
			if !auth.Token.AllowsModel(mr.ModelID) {
				continue
			}
			if !seen[mr.ModelID] {
				seen[mr.ModelID] = true
				models = append(models, mr.ModelID)
			}
		}
	}
	sort.Strings(models)
	return models, nil
}

// Handle 执行一次网关调用编排。
func (g *Gateway) Handle(ctx context.Context, req HandleRequest) (HandleResponse, error) {
	started := time.Now().UTC()
	if g.Metrics != nil {
		g.Metrics.RequestsTotal.Add(1)
	}
	if !req.Kind.Valid() {
		return HandleResponse{}, shared.NewSafeError(shared.ErrInvalidRequest, "不支持的协议入口")
	}

	reqID := req.RequestID
	if !reqID.Valid() {
		var err error
		reqID, err = g.IDGen.NewID()
		if err != nil {
			return HandleResponse{}, err
		}
	}

	// 1. 鉴权（C1 零窗口 + 禁用/过期校验）
	auth, err := g.AuthenticateAPIKey(ctx, req.APIKey)
	if err != nil {
		g.incError()
		return HandleResponse{RequestID: reqID}, err
	}

	// 1b. 单令牌 IP 白名单校验
	if !auth.Token.AllowsIP(req.ClientIP) {
		g.incError()
		return HandleResponse{RequestID: reqID}, shared.NewSafeError(shared.ErrForbidden, "当前来源 IP 不在令牌白名单内")
	}

	// 2. 提取请求元数据与输入规模（A1，支持 Gemini URL 模型名）
	meta, err := protocol.ExtractMetadataFromRequest(req.Kind, req.ModelHint, req.Payload)
	if err != nil {
		g.incError()
		return HandleResponse{RequestID: reqID}, err
	}
	if req.StreamHint {
		meta.Stream = true
	}

	// 2b. 单令牌模型白名单校验
	if !auth.Token.AllowsModel(meta.Model) {
		g.incError()
		return HandleResponse{RequestID: reqID}, shared.NewSafeError(shared.ErrForbidden, "当前令牌无权调用该模型")
	}

	// 3. 解析令牌与客户双重授权的分组与模型费率
	grp, rate, err := g.selectGroupAndRate(ctx, auth.Customer, auth.Token, meta.Model)
	if err != nil {
		g.incError()
		return HandleResponse{RequestID: reqID}, err
	}

	// 3b. 单令牌独立额度预检
	tokRemain := auth.Token.RemainingQuota()
	if tokRemain == 0 {
		g.incError()
		if g.Metrics != nil {
			g.Metrics.InsufficientBalance.Add(1)
		}
		return HandleResponse{RequestID: reqID}, shared.NewSafeError(shared.ErrInsufficientBalance, "该令牌可用额度已耗尽")
	}

	// 4. B1: Responses previous_response_id 强归属校验（customer_id + group_id）
	var pinnedChannelID int64
	if req.Kind == protocol.KindOpenAIResponses && meta.PreviousResponseID != "" {
		route, err := g.ResponseRoutes.Lookup(ctx, meta.PreviousResponseID)
		if err != nil || route.CustomerID != auth.Customer.ID || route.GroupID != grp.ID {
			g.incError()
			return HandleResponse{RequestID: reqID}, shared.NewSafeError(shared.ErrNotFound, "指定的 previous_response_id 不存在")
		}
		pinnedChannelID = route.ChannelID
	}

	// 5. 选候选上游渠道（按健康+优先级分组内加权均衡）
	candidates, err := g.selectChannels(ctx, grp, req.Kind, meta.Model, pinnedChannelID)
	if err != nil {
		g.incError()
		return HandleResponse{RequestID: reqID}, err
	}

	// 6. A1: 在途预估
	defaultMax := g.DefaultMaxTokens
	if grp.DefaultMaxTokens > 0 {
		defaultMax = grp.DefaultMaxTokens
	}
	estMicro := billing.Estimate(billing.EstimateInput{
		InputBytes: meta.InputBytes,
		ImageCount: meta.ImageCount,
		MaxTokens:  meta.MaxTokens,
	}, rate, grp.PriceRatioPermille, defaultMax)

	concMax := auth.Token.EffectiveConcurrency(grp.ConcurrencyMax)
	arrearsLimit := auth.Token.EffectiveArrearsLimit(grp.ArrearsLimitMicro)

	// 7. 原子准入（含客户余额/欠费上限 + 单令牌独立余额租约）
	if err := g.admitWithHydrate(ctx, reqID, auth.Customer.ID, auth.Token.ID, estMicro, concMax, arrearsLimit, tokRemain); err != nil {
		g.incError()
		status := "busy"
		code := "server_busy"
		if errors.Is(err, shared.ErrInsufficientBalance) {
			status = "insufficient_balance"
			code = "insufficient_balance"
			if g.Metrics != nil {
				g.Metrics.InsufficientBalance.Add(1)
			}
		} else if g.Metrics != nil {
			g.Metrics.AdmissionRejected.Add(1)
		}
		g.recordBestEffort(ctx, ports.CallRecord{
			RequestID:      reqID.String(),
			CustomerID:     auth.Customer.ID,
			TokenID:        auth.Token.ID,
			Protocol:       req.Kind,
			Model:          meta.Model,
			GroupID:        grp.ID,
			EstimatedMicro: estMicro,
			ClientIP:       req.ClientIP,
			Status:         status,
			ErrorCode:      code,
			CreatedAt:      started,
			FinishedAt:     ptrTime(time.Now().UTC()),
		})
		return HandleResponse{RequestID: reqID}, err
	}

	settled := false
	defer func() {
		if !settled && g.Admission != nil {
			_ = g.Admission.Release(context.Background(), reqID, auth.Customer.ID, auth.Token.ID)
		}
	}()

	_ = g.Tokens.TouchLastUsed(ctx, auth.Token.ID, started)

	// 8. 依次尝试候选渠道；首字节前可切换，已输出内容绝不切换拼接
	var chosenChannel channel.Channel
	var upRes ports.UpstreamResult
	var targetKind protocol.Kind

	for idx, ch := range candidates {
		chosenChannel = ch
		targetKind = targetProtocolKind(req.Kind, ch.Protocol)
		upPayload, convErr := g.Converter.Convert(req.Kind, targetKind, req.Payload)
		if convErr != nil {
			g.incError()
			g.recordBestEffort(ctx, ports.CallRecord{
				RequestID:      reqID.String(),
				CustomerID:     auth.Customer.ID,
				TokenID:        auth.Token.ID,
				Protocol:       req.Kind,
				Model:          meta.Model,
				GroupID:        grp.ID,
				ChannelID:      ch.ID,
				EstimatedMicro: estMicro,
				ClientIP:       req.ClientIP,
				Status:         "invalid_request",
				ErrorCode:      "invalid_request",
				CreatedAt:      started,
				FinishedAt:     ptrTime(time.Now().UTC()),
			})
			return HandleResponse{RequestID: reqID}, convErr
		}

		// 渠道级模型映射重写 + 跨协议流式标记同步
		targetModel := ch.ResolveModel(meta.Model)
		upPayload = protocol.RewriteModel(targetKind, upPayload, targetModel)
		upPayload = protocol.EnsureStreamFlag(targetKind, upPayload, meta.Stream)

		if idx > 0 && g.Metrics != nil {
			g.Metrics.UpstreamSwitches.Add(1)
		}

		translator := protocol.NewStreamTranslator(targetKind, req.Kind, meta.Model, reqID.String())
		upRes, err = g.Upstream.Call(ctx, ports.UpstreamRequest{
			Channel:        ch,
			TargetProtocol: targetKind,
			TargetModel:    targetModel,
			Payload:        upPayload,
			Stream:         meta.Stream,
			RequestID:      reqID,
		}, func(ev ports.UpstreamEvent, class protocol.EventClass) error {
			if req.OnRawEvent == nil {
				return nil
			}
			if targetKind == req.Kind {
				if len(ev.Raw) > 0 {
					return req.OnRawEvent(ev.Raw)
				}
				return nil
			}
			frames := translator.Translate(ev.EventName, ev.Data, ev.Raw)
			for _, f := range frames {
				if wErr := req.OnRawEvent(f); wErr != nil {
					return wErr
				}
			}
			return nil
		})

		if err == nil {
			if meta.Stream && targetKind != req.Kind && req.OnRawEvent != nil && ctx.Err() == nil {
				for _, f := range translator.Flush() {
					_ = req.OnRawEvent(f)
				}
			}
			g.markChannelHealthy(context.Background(), ch)
			break
		}

		if !errors.Is(err, shared.ErrUpstreamRateLimited) && !errors.Is(err, shared.ErrInvalidRequest) && !upRes.FirstByteHit {
			g.recordChannelFailure(context.Background(), ch)
		}

		if upRes.FirstByteHit || errors.Is(err, shared.ErrInvalidRequest) {
			break
		}
	}

	finished := time.Now().UTC()
	bgCtx, bgCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bgCancel()

	// 9. 未交付任何有效内容 → 不收费，直接释放占位并记录元数据
	if err != nil && !upRes.FirstByteHit {
		g.incError()
		errCode := "upstream_error"
		if errors.Is(err, shared.ErrUpstreamRateLimited) {
			errCode = "rate_limited"
		} else if errors.Is(err, shared.ErrInvalidRequest) {
			errCode = "invalid_request"
		}
		g.recordBestEffort(bgCtx, ports.CallRecord{
			RequestID:      reqID.String(),
			CustomerID:     auth.Customer.ID,
			TokenID:        auth.Token.ID,
			Protocol:       req.Kind,
			Model:          meta.Model,
			GroupID:        grp.ID,
			ChannelID:      chosenChannel.ID,
			EstimatedMicro: estMicro,
			ClientIP:       req.ClientIP,
			Status:         "failed",
			ErrorCode:      errCode,
			CreatedAt:      started,
			FinishedAt:     &finished,
		})
		return HandleResponse{RequestID: reqID}, err
	}

	// 10. 已交付内容 → 必须结算
	usage := upRes.Usage
	isEstimated := false
	status := "ok"
	note := ""
	disconnected := upRes.Disconnected || ctx.Err() != nil
	if disconnected || !upRes.HasUsage {
		if disconnected {
			status = "disconnected"
			if g.Metrics != nil {
				g.Metrics.RequestsDisconnected.Add(1)
			}
		}
		if !upRes.HasUsage {
			estUsage, _ := billing.DisconnectEstimate(meta.InputBytes, meta.ImageCount, upRes.OutputBytes, rate, grp.PriceRatioPermille, g.DisconnectBytesPTok)
			usage = estUsage
			isEstimated = true
			note = "断连估算"
		}
	}
	cost := billing.Cost(usage, rate, grp.PriceRatioPermille)

	if req.Kind == protocol.KindOpenAIResponses && upRes.ResponseID != "" && g.ResponseRoutes != nil {
		_ = g.ResponseRoutes.Save(bgCtx, ports.ResponseRoute{
			ResponseID: upRes.ResponseID,
			CustomerID: auth.Customer.ID,
			GroupID:    grp.ID,
			ChannelID:  chosenChannel.ID,
			CreatedAt:  finished,
		})
	}

	rec := ports.CallRecord{
		RequestID:      reqID.String(),
		CustomerID:     auth.Customer.ID,
		TokenID:        auth.Token.ID,
		Protocol:       req.Kind,
		Model:          meta.Model,
		GroupID:        grp.ID,
		ChannelID:      chosenChannel.ID,
		EstimatedMicro: estMicro,
		ActualMicro:    cost,
		InputTokens:    usage.InputTokens,
		OutputTokens:   usage.OutputTokens,
		IsEstimated:    isEstimated,
		ClientIP:       req.ClientIP,
		Status:         status,
		FirstByteMS:    upRes.FirstByteMS,
		CreatedAt:      started,
		FinishedAt:     &finished,
	}

	if g.Settler != nil {
		invalPrefix := ""
		if auth.Token.QuotaLimitMicro >= 0 {
			invalPrefix = auth.Token.Prefix
		}
		_, settleErr := g.Settler.Settle(bgCtx, settlement.Input{
			RequestID:             reqID,
			CustomerID:            auth.Customer.ID,
			TokenID:               auth.Token.ID,
			InvalidateTokenPrefix: invalPrefix,
			CostMicro:             cost,
			IsEstimated:           isEstimated,
			Note:                  note,
			Record:                rec,
		})
		if settleErr == nil {
			settled = true
		} else {
			settled = true
			g.logWarn(reqID.String(), "settlement degraded to pending queue/sync_dirty", map[string]any{"error": settleErr.Error()})
		}
	}

	if err != nil {
		g.incError()
		if meta.Stream && req.OnRawEvent != nil && ctx.Err() == nil {
			_ = req.OnRawEvent(protocol.FormatSSEErrorEvent(req.Kind, err, reqID.String()))
		}
		return HandleResponse{RequestID: reqID, Stream: meta.Stream, CostMicro: cost, Usage: usage, Estimated: isEstimated}, err
	}

	var respBody []byte
	if !meta.Stream {
		respBody, err = g.Converter.ConvertResponse(targetKind, req.Kind, upRes.Body)
		if err != nil {
			g.incError()
			return HandleResponse{RequestID: reqID, CostMicro: cost, Usage: usage, Estimated: isEstimated}, err
		}
	}
	if g.Metrics != nil {
		g.Metrics.RequestsOK.Add(1)
	}
	return HandleResponse{
		RequestID: reqID,
		Stream:    meta.Stream,
		Body:      respBody,
		CostMicro: cost,
		Usage:     usage,
		Estimated: isEstimated,
	}, nil
}

func (g *Gateway) admitWithHydrate(ctx context.Context, reqID requestid.ID, customerID, tokenID int64, est money.MicroYuan, concMax int, arrearsLimit, tokenRemain int64) error {
	if g.Admission == nil {
		return shared.NewSafeError(shared.ErrAdmissionPaused, "准入组件未就绪")
	}
	res, err := g.Admission.TryAdmitWithToken(ctx, reqID, customerID, tokenID, est, concMax, arrearsLimit, tokenRemain)
	if err != nil {
		return shared.NewSafeError(shared.ErrAdmissionPaused, "准入服务暂时不可用，请稍后重试")
	}
	if res == ports.AdmitBalanceMissing {
		cust, gErr := g.Customers.GetByID(ctx, customerID)
		if gErr != nil {
			return shared.NewSafeError(shared.ErrAdmissionPaused, "准入服务暂时不可用，请稍后重试")
		}
		if cust.SyncDirty {
			return shared.NewSafeError(shared.ErrAdmissionPaused, "账户同步中，请稍后重试")
		}
		if sErr := g.Admission.SetBalance(ctx, customerID, cust.Balance); sErr != nil {
			return shared.NewSafeError(shared.ErrAdmissionPaused, "准入服务暂时不可用，请稍后重试")
		}
		res, err = g.Admission.TryAdmitWithToken(ctx, reqID, customerID, tokenID, est, concMax, arrearsLimit, tokenRemain)
		if err != nil {
			return shared.NewSafeError(shared.ErrAdmissionPaused, "准入服务暂时不可用，请稍后重试")
		}
	}

	switch res {
	case ports.AdmitOK:
		return nil
	case ports.AdmitInsufficientFunds:
		return shared.NewSafeError(shared.ErrInsufficientBalance, "余额或令牌额度不足，请充值后重试")
	case ports.AdmitArrearsProjected:
		return shared.NewSafeError(shared.ErrInsufficientBalance, "并发在途预估超出可用余额/令牌限额，请等待前序请求完成或充值后重试")
	case ports.AdmitConcurrencyFull:
		return shared.NewSafeError(shared.ErrBusy, "并发请求已达上限，请稍后重试")
	case ports.AdmitPaused:
		return shared.NewSafeError(shared.ErrAdmissionPaused, "服务繁忙或账户同步中，请稍后重试")
	case ports.AdmitDuplicate:
		return shared.NewSafeError(shared.ErrInvalidRequest, "重复的请求 ID")
	default:
		return shared.NewSafeError(shared.ErrBusy, "服务器繁忙，请稍后重试")
	}
}

// selectGroupAndRate 同时校验令牌授权分组与客户当前所属分组（C1 防分组剥离后旧令牌继续越权使用）。
func (g *Gateway) selectGroupAndRate(ctx context.Context, cust customer.Customer, tok token.Token, model string) (group.Group, billing.Rate, error) {
	if len(tok.GroupIDs) == 0 {
		return group.Group{}, billing.Rate{}, shared.NewSafeError(shared.ErrForbidden, "该令牌未绑定任何分组")
	}
	var allowedIDs []int64
	for _, gid := range tok.GroupIDs {
		if cust.BelongsToGroup(gid) {
			allowedIDs = append(allowedIDs, gid)
		}
	}
	if len(allowedIDs) == 0 {
		return group.Group{}, billing.Rate{}, shared.NewSafeError(shared.ErrForbidden, "当前账号未被分配该令牌对应的分组")
	}
	groups, err := g.Groups.ListByIDs(ctx, allowedIDs)
	if err != nil {
		return group.Group{}, billing.Rate{}, err
	}
	for _, grp := range groups {
		if mr, ok := grp.FindModelRate(model); ok {
			return grp, billing.Rate{
				InputMicroPerMillion:  mr.InputMicroPerMillion,
				OutputMicroPerMillion: mr.OutputMicroPerMillion,
			}, nil
		}
	}
	return group.Group{}, billing.Rate{}, shared.NewSafeError(shared.ErrForbidden, "当前令牌无权访问请求的模型")
}

func (g *Gateway) selectChannels(ctx context.Context, grp group.Group, kind protocol.Kind, model string, pinnedID int64) ([]channel.Channel, error) {
	if len(grp.ChannelIDs) == 0 {
		return nil, shared.NewSafeError(shared.ErrBusy, "当前分组暂无可用上游渠道")
	}
	all, err := g.Channels.ListByIDs(ctx, grp.ChannelIDs)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var out []channel.Channel
	for _, ch := range all {
		if !ch.SupportsUsage {
			continue
		}
		if !ch.SupportsModel(model) {
			continue
		}
		if (kind == protocol.KindOpenAIResponses || kind == protocol.KindOpenAIEmbeddings) && ch.Protocol != channel.ProtocolOpenAI {
			continue
		}
		if pinnedID > 0 && ch.ID != pinnedID {
			continue
		}
		if !ch.IsAvailable(now) {
			continue
		}
		out = append(out, ch)
	}
	if len(out) == 0 {
		if pinnedID > 0 {
			return nil, shared.NewSafeError(shared.ErrNotFound, "指定的 previous_response_id 对应渠道不可用")
		}
		return nil, shared.NewSafeError(shared.ErrBusy, "服务器繁忙，暂无可用渠道")
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Healthy != out[j].Healthy {
			return out[i].Healthy
		}
		return out[i].Priority < out[j].Priority
	})
	return weightedOrderWithinTiers(out), nil
}

// weightedOrderWithinTiers 在同 (Healthy, Priority) 层内按 Weight 执行密码学随机无放回加权排序，支持负载均衡与故障切换。
func weightedOrderWithinTiers(chs []channel.Channel) []channel.Channel {
	if len(chs) <= 1 {
		return chs
	}
	result := make([]channel.Channel, 0, len(chs))
	start := 0
	for start < len(chs) {
		end := start + 1
		for end < len(chs) && chs[end].Healthy == chs[start].Healthy && chs[end].Priority == chs[start].Priority {
			end++
		}
		tier := append([]channel.Channel(nil), chs[start:end]...)
		for len(tier) > 0 {
			totalW := int64(0)
			for _, c := range tier {
				totalW += int64(c.EffectiveWeight())
			}
			pickIdx := 0
			if totalW > 1 && len(tier) > 1 {
				if rn, err := rand.Int(rand.Reader, big.NewInt(totalW)); err == nil {
					target := rn.Int64()
					var acc int64
					for i, c := range tier {
						acc += int64(c.EffectiveWeight())
						if target < acc {
							pickIdx = i
							break
						}
					}
				}
			}
			result = append(result, tier[pickIdx])
			tier = append(tier[:pickIdx], tier[pickIdx+1:]...)
		}
		start = end
	}
	return result
}

func targetProtocolKind(clientKind protocol.Kind, chProto channel.Protocol) protocol.Kind {
	if clientKind == protocol.KindOpenAIResponses {
		return protocol.KindOpenAIResponses
	}
	if clientKind == protocol.KindOpenAIEmbeddings {
		return protocol.KindOpenAIEmbeddings
	}
	switch chProto {
	case channel.ProtocolAnthropic:
		return protocol.KindAnthropicMessages
	case channel.ProtocolGemini:
		return protocol.KindGeminiGenerate
	default:
		return protocol.KindOpenAIChat
	}
}

func (g *Gateway) markChannelHealthy(ctx context.Context, ch channel.Channel) {
	if !ch.Healthy || ch.ConsecutiveFailures > 0 || ch.CooldownUntil != nil {
		_ = g.Channels.UpdateHealth(ctx, ch.ID, true, 0, nil)
	}
}

func (g *Gateway) recordChannelFailure(ctx context.Context, ch channel.Channel) {
	threshold := g.CircuitThreshold
	if threshold <= 0 {
		threshold = 5
	}
	cooldown := g.CircuitCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	nextFails := ch.ConsecutiveFailures + 1
	healthy := ch.Healthy
	var until *time.Time
	if nextFails >= threshold {
		healthy = false
		t := time.Now().UTC().Add(cooldown)
		until = &t
		if g.Metrics != nil {
			g.Metrics.CircuitOpens.Add(1)
			g.Metrics.RecordAlert("warn", "channel_circuit_open", "渠道连续故障已熔断: "+ch.Name)
		}
	}
	_ = g.Channels.UpdateHealth(ctx, ch.ID, healthy, nextFails, until)
}

func (g *Gateway) recordBestEffort(ctx context.Context, rec ports.CallRecord) {
	if g.Ledger != nil {
		_ = g.Ledger.InsertCallRecord(ctx, rec)
	}
}

func (g *Gateway) incError() {
	if g.Metrics != nil {
		g.Metrics.RequestsError.Add(1)
	}
}

func (g *Gateway) logWarn(reqID, msg string, fields map[string]any) {
	if g.Logger != nil {
		g.Logger.Warn("gateway", reqID, msg, fields)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
