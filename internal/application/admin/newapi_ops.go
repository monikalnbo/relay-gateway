package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

var validUsernameRe = regexp.MustCompile(`^[a-zA-Z0-9_.\-\p{Han}]{2,32}$`)

func isReservedUsername(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "admin", "administrator", "root", "superadmin", "superuser",
		"system", "sysadmin", "operator", "owner", "staff", "security", "audit":
		return true
	}
	for _, p := range []string{"admin_", "admin-", "admin.", "root_", "root-", "sysadmin_", "sys_", "super_"} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

func validateEmail(raw string, required bool) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		if required {
			return "", shared.NewParamError("email", "邮箱必填")
		}
		return "", nil
	}
	if len(s) > 120 {
		return "", shared.NewParamError("email", "邮箱格式过长")
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s || !strings.Contains(s, "@") {
		return "", shared.NewParamError("email", "邮箱格式不合法")
	}
	parts := strings.Split(s, "@")
	if len(parts) != 2 || !strings.Contains(parts[1], ".") {
		return "", shared.NewParamError("email", "邮箱域名不合法")
	}
	return s, nil
}

// RegisterInput 客户自助注册输入。
type RegisterInput struct {
	Name       string
	Email      string
	Password   string
	InviteCode string
	ClientIP   string
	RequestID  string
}

// RegisterResult 自助注册结果（含防薅判断后的实际赠送额）。
type RegisterResult struct {
	Customer  customer.Customer
	GiftMicro money.MicroYuan
	Note      string
}

// RegisterCustomer 公开自助注册：校系统开关、邮箱校验、可选邀请码、每 IP 每日体验金限频与默认分组绑定。
func (a *Admin) RegisterCustomer(ctx context.Context, in RegisterInput) (RegisterResult, error) {
	opts := ports.DefaultSystemOptions()
	if a.Options != nil {
		if loaded, err := a.Options.GetOptions(ctx); err == nil {
			opts = loaded
		}
	}
	if !opts.RegisterEnabled {
		return RegisterResult{}, shared.NewSafeError(shared.ErrForbidden, "当前系统已关闭自助注册，请联系管理员")
	}
	name := strings.TrimSpace(in.Name)
	if !validUsernameRe.MatchString(name) {
		return RegisterResult{}, shared.NewParamError("name", "用户名需为 2-32 位字母、数字、下划线或汉字")
	}
	if isReservedUsername(name) {
		return RegisterResult{}, shared.NewParamError("name", "该用户名属于系统保留身份，禁止公开注册")
	}
	if err := validatePasswordLength(in.Password); err != nil {
		return RegisterResult{}, err
	}
	email, err := validateEmail(in.Email, opts.RegisterRequireEmail)
	if err != nil {
		return RegisterResult{}, err
	}

	var inviterID *int64
	invCode := strings.TrimSpace(in.InviteCode)
	if invCode != "" {
		inv, err := a.Customers.GetByAffCode(ctx, invCode)
		if err != nil {
			if opts.RegisterRequireInvite {
				return RegisterResult{}, shared.NewParamError("invite_code", "邀请码无效")
			}
		} else if inv.Status != customer.StatusFrozen {
			id := inv.ID
			inviterID = &id
		}
	} else if opts.RegisterRequireInvite {
		return RegisterResult{}, shared.NewParamError("invite_code", "系统当前需要有效邀请码才能注册")
	}

	// 决定默认注册分组
	var defaultGID int64
	if opts.RegisterDefaultGroup > 0 {
		if g, err := a.Groups.GetByID(ctx, opts.RegisterDefaultGroup); err == nil {
			defaultGID = g.ID
		}
	}
	if defaultGID == 0 {
		if allGroups, err := a.Groups.List(ctx); err == nil && len(allGroups) > 0 {
			for _, g := range allGroups {
				if g.Name == "default" {
					defaultGID = g.ID
					break
				}
			}
			if defaultGID == 0 {
				for _, g := range allGroups {
					if g.IsPublic {
						defaultGID = g.ID
						break
					}
				}
			}
			if defaultGID == 0 {
				defaultGID = allGroups[0].ID
			}
		}
	}

	// 防薅保护：计算该 IP 近 24 小时已领体验金次数
	gift := money.MicroYuan(opts.RegisterGiftMicro)
	if gift < 0 {
		gift = 0
	}
	note := "自助注册赠送体验金"
	if gift > 0 && opts.RegisterGiftMaxPerIP > 0 && strings.TrimSpace(in.ClientIP) != "" {
		if cnt, err := a.Customers.CountRegisterGiftsByIPSince(ctx, in.ClientIP, time.Now().UTC().Add(-24*time.Hour)); err == nil && cnt >= opts.RegisterGiftMaxPerIP {
			gift = 0
			note = "该 IP 今日体验金领取次数已达上限，已正常开通账户（0 元起步）"
		}
	}

	hash, err := a.Hasher.Hash(in.Password)
	if err != nil {
		return RegisterResult{}, err
	}

	var gids []int64
	if defaultGID > 0 {
		gids = []int64{defaultGID}
	}
	created, err := a.Customers.Create(ctx, customer.Customer{
		Name:         name,
		Email:        email,
		PasswordHash: hash,
		Role:         customer.RoleCustomer, // 强锁普通客户，绝不信任输入
		Balance:      gift,
		GroupID:      defaultGID,
		GroupIDs:     gids,
		Status:       customer.StatusActive,
		TokenVersion: 1,
		InviterID:    inviterID,
	}, gift)
	if err != nil {
		return RegisterResult{}, err
	}
	if defaultGID > 0 {
		_ = a.Customers.SetCustomerGroups(ctx, created.ID, []int64{defaultGID}, defaultGID, created.ID)
		if refreshed, gErr := a.Customers.GetByID(ctx, created.ID); gErr == nil {
			created = refreshed
		}
	}
	if a.Admission != nil {
		_ = a.Admission.SetBalance(ctx, created.ID, created.Balance)
		_ = a.Admission.SetCustomerVersion(ctx, created.ID, created.TokenVersion)
	}

	actor := Actor{CustomerID: created.ID, Role: customer.RoleCustomer, ClientIP: in.ClientIP, RequestID: in.RequestID}
	a.audit(ctx, actor, "customer.register", "customer", fmt.Sprintf("%d", created.ID), map[string]any{
		"name":       created.Name,
		"email":      created.Email,
		"group_id":   defaultGID,
		"inviter_id": inviterID,
		"gift_micro": gift,
	})
	return RegisterResult{Customer: created, GiftMicro: gift, Note: note}, nil
}

// ChangeMyPassword 客户本人改密，并递增 token_version 失效旧会话与缓存。
func (a *Admin) ChangeMyPassword(ctx context.Context, actor Actor, oldPassword, newPassword string) error {
	if actor.CustomerID <= 0 {
		return shared.NewSafeError(shared.ErrUnauthorized, "请先登录")
	}
	if err := validatePasswordLength(newPassword); err != nil {
		return err
	}
	c, err := a.Customers.GetByID(ctx, actor.CustomerID)
	if err != nil {
		return err
	}
	if err := a.Hasher.Compare(c.PasswordHash, oldPassword); err != nil {
		return shared.NewSafeError(shared.ErrUnauthorized, "原密码错误")
	}
	hash, err := a.Hasher.Hash(newPassword)
	if err != nil {
		return err
	}
	if err := a.Customers.UpdatePasswordHash(ctx, actor.CustomerID, hash); err != nil {
		return err
	}
	a.invalidateCustomerCaches(ctx, actor.CustomerID)
	a.audit(ctx, actor, "customer.change_password", "customer", fmt.Sprintf("%d", actor.CustomerID), map[string]any{"version_bumped": true})
	return nil
}

// UpdateCustomerProfile 管理员修改客户备注或邮箱。
func (a *Admin) UpdateCustomerProfile(ctx context.Context, actor Actor, customerID int64, note string, email *string) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	existing, err := a.Customers.GetByID(ctx, customerID)
	if err != nil {
		return err
	}
	nextEmail := existing.Email
	if email != nil {
		parsed, err := validateEmail(*email, false)
		if err != nil {
			return err
		}
		nextEmail = parsed
	}
	if err := a.Customers.UpdateProfile(ctx, customerID, strings.TrimSpace(note), nextEmail); err != nil {
		return err
	}
	a.audit(ctx, actor, "customer.profile", "customer", fmt.Sprintf("%d", customerID), map[string]any{"note": note, "email": nextEmail})
	return nil
}

// CreateTokenInput 全功能签发令牌输入（对标 New API：独立额度/过期/模型白名单/IP 白名单/启停）。
type CreateTokenInput struct {
	OwnerID           int64
	Name              string
	GroupIDs          []int64
	Enabled           *bool
	ConcurrencyMax    int
	ArrearsLimitMicro int64
	QuotaLimitMicro   *int64     // nil/-1 = 不限独立额度
	ExpiredAt         *time.Time // nil = 永不过期
	Models            []string
	AllowIPs          []string
}

func validateIPRules(ips []string) ([]string, error) {
	var clean []string
	for _, raw := range ips {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			if _, err := netip.ParsePrefix(s); err != nil {
				return nil, shared.NewParamError("allow_ips", fmt.Sprintf("CIDR 格式无效: %s", s))
			}
		} else {
			if _, err := netip.ParseAddr(s); err != nil {
				return nil, shared.NewParamError("allow_ips", fmt.Sprintf("IP 格式无效: %s", s))
			}
		}
		clean = append(clean, s)
	}
	return clean, nil
}

func cleanModelsSlice(ms []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range ms {
		s := strings.TrimSpace(m)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (a *Admin) CreateTokenExtended(ctx context.Context, in CreateTokenInput, actor Actor) (token.Token, string, error) {
	if actor.Role != customer.RoleAdmin && actor.CustomerID != in.OwnerID {
		return token.Token{}, "", shared.NewSafeError(shared.ErrForbidden, "无权为其他客户创建令牌")
	}
	if strings.TrimSpace(in.Name) == "" {
		return token.Token{}, "", shared.NewParamError("name", "令牌名称必填")
	}
	cleanIPs, err := validateIPRules(in.AllowIPs)
	if err != nil {
		return token.Token{}, "", err
	}
	cleanModels := cleanModelsSlice(in.Models)
	quotaLimit := int64(-1)
	if in.QuotaLimitMicro != nil {
		if *in.QuotaLimitMicro < -1 {
			return token.Token{}, "", shared.NewParamError("quota_limit_micro", "quota_limit_micro 不能小于 -1")
		}
		quotaLimit = *in.QuotaLimitMicro
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	concMax := in.ConcurrencyMax
	if concMax < 0 {
		concMax = 0
	}
	arrearsLimit := in.ArrearsLimitMicro
	if arrearsLimit < -1 {
		arrearsLimit = -1
	}

	owner, err := a.Customers.GetByID(ctx, in.OwnerID)
	if err != nil {
		return token.Token{}, "", err
	}
	gids := uniqueInt64(in.GroupIDs)
	if len(gids) == 0 {
		if len(owner.GroupIDs) > 0 {
			gids = uniqueInt64(owner.GroupIDs)
		} else if owner.GroupID > 0 {
			gids = []int64{owner.GroupID}
		}
	}
	if len(gids) == 0 {
		return token.Token{}, "", shared.NewParamError("group_ids", "当前账号尚未分配可用分组，请联系管理员分配")
	}
	if actor.Role != customer.RoleAdmin {
		for _, gid := range gids {
			if !owner.BelongsToGroup(gid) {
				return token.Token{}, "", shared.NewSafeError(shared.ErrForbidden, "无权绑定未分配给当前账号的分组")
			}
		}
	}
	groups, err := a.Groups.ListByIDs(ctx, gids)
	if err != nil || len(groups) != len(gids) {
		return token.Token{}, "", shared.NewParamError("group_ids", "包含不存在的分组")
	}
	if actor.Role == customer.RoleAdmin {
		missing := false
		merged := append([]int64(nil), owner.GroupIDs...)
		if owner.GroupID > 0 {
			merged = append(merged, owner.GroupID)
		}
		for _, gid := range gids {
			if !owner.BelongsToGroup(gid) {
				missing = true
				merged = append(merged, gid)
			}
		}
		if missing {
			merged = uniqueInt64(merged)
			primary := owner.GroupID
			if primary <= 0 && len(merged) > 0 {
				primary = merged[0]
			}
			_ = a.Customers.SetCustomerGroups(ctx, in.OwnerID, merged, primary, actor.CustomerID)
		}
	}

	pfxBytes := make([]byte, 6)
	secBytes := make([]byte, 24)
	if _, err := rand.Read(pfxBytes); err != nil {
		return token.Token{}, "", err
	}
	if _, err := rand.Read(secBytes); err != nil {
		return token.Token{}, "", err
	}
	prefix := "sk-rg-" + hex.EncodeToString(pfxBytes)
	secret := prefix + "-" + hex.EncodeToString(secBytes)

	created, err := a.Tokens.Create(ctx, token.Token{
		CustomerID:        in.OwnerID,
		Name:              strings.TrimSpace(in.Name),
		Prefix:            prefix,
		Hash:              token.HashSecret(secret),
		Enabled:           enabled,
		GroupIDs:          gids,
		ConcurrencyMax:    concMax,
		ArrearsLimitMicro: arrearsLimit,
		QuotaLimitMicro:   quotaLimit,
		ExpiredAt:         in.ExpiredAt,
		Models:            cleanModels,
		AllowIPs:          cleanIPs,
	})
	if err != nil {
		return token.Token{}, "", err
	}
	a.audit(ctx, actor, "token.create", "token", fmt.Sprintf("%d", created.ID), map[string]any{
		"customer_id":       in.OwnerID,
		"prefix":            prefix,
		"group_ids":         created.GroupIDs,
		"quota_limit_micro": created.QuotaLimitMicro,
	})
	return created, secret, nil
}

// UpdateTokenInput 支持客户自助及管理员全功能调整单个令牌。
type UpdateTokenInput struct {
	TokenID           int64
	Name              *string
	Enabled           *bool
	GroupIDs          []int64
	ConcurrencyMax    *int
	ArrearsLimitMicro *int64
	QuotaLimitMicro   *int64
	ExpiredAt         *time.Time
	ClearExpiry       bool
	Models            []string
	AllowIPs          []string
}

func (a *Admin) UpdateTokenExtended(ctx context.Context, actor Actor, in UpdateTokenInput) error {
	existing, err := a.Tokens.GetByID(ctx, in.TokenID)
	if err != nil {
		return shared.NewSafeError(shared.ErrNotFound, "令牌不存在")
	}
	if actor.Role != customer.RoleAdmin && existing.CustomerID != actor.CustomerID {
		return shared.NewSafeError(shared.ErrNotFound, "令牌不存在")
	}

	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		existing.Name = strings.TrimSpace(*in.Name)
	}
	if in.Enabled != nil {
		existing.Enabled = *in.Enabled
	}
	if in.GroupIDs != nil {
		gids := uniqueInt64(in.GroupIDs)
		if len(gids) == 0 {
			return shared.NewParamError("group_ids", "令牌至少需要绑定一个分组")
		}
		if actor.Role != customer.RoleAdmin {
			owner, err := a.Customers.GetByID(ctx, existing.CustomerID)
			if err != nil {
				return err
			}
			for _, gid := range gids {
				if !owner.BelongsToGroup(gid) {
					return shared.NewSafeError(shared.ErrForbidden, "无权绑定未分配给当前账号的分组")
				}
			}
		}
		groups, err := a.Groups.ListByIDs(ctx, gids)
		if err != nil || len(groups) != len(gids) {
			return shared.NewParamError("group_ids", "包含不存在的分组")
		}
		existing.GroupIDs = gids
	}
	if in.ConcurrencyMax != nil {
		if *in.ConcurrencyMax < 0 {
			return shared.NewParamError("concurrency_max", "concurrency_max 不能小于 0")
		}
		existing.ConcurrencyMax = *in.ConcurrencyMax
	}
	if in.ArrearsLimitMicro != nil {
		if *in.ArrearsLimitMicro < -1 {
			return shared.NewParamError("arrears_limit_micro", "arrears_limit_micro 不能小于 -1")
		}
		existing.ArrearsLimitMicro = *in.ArrearsLimitMicro
	}
	if in.QuotaLimitMicro != nil {
		if *in.QuotaLimitMicro < -1 {
			return shared.NewParamError("quota_limit_micro", "quota_limit_micro 不能小于 -1")
		}
		existing.QuotaLimitMicro = *in.QuotaLimitMicro
	}
	if in.ClearExpiry {
		existing.ExpiredAt = nil
	} else if in.ExpiredAt != nil {
		t := *in.ExpiredAt
		existing.ExpiredAt = &t
	}
	if in.Models != nil {
		existing.Models = cleanModelsSlice(in.Models)
	}
	if in.AllowIPs != nil {
		cleanIPs, err := validateIPRules(in.AllowIPs)
		if err != nil {
			return err
		}
		existing.AllowIPs = cleanIPs
	}

	if err := a.Tokens.Update(ctx, existing); err != nil {
		return err
	}
	if a.Admission != nil {
		_ = a.Admission.InvalidateToken(ctx, existing.Prefix)
	}
	a.audit(ctx, actor, "token.update", "token", fmt.Sprintf("%d", in.TokenID), map[string]any{
		"enabled":           existing.Enabled,
		"group_ids":         existing.GroupIDs,
		"quota_limit_micro": existing.QuotaLimitMicro,
	})
	return nil
}

// GetOptions 读取系统设置。
func (a *Admin) GetOptions(ctx context.Context, actor Actor) (ports.SystemOptions, error) {
	if err := a.requireAdmin(actor); err != nil {
		return ports.SystemOptions{}, err
	}
	if a.Options == nil {
		return ports.DefaultSystemOptions(), nil
	}
	return a.Options.GetOptions(ctx)
}

// UpdateOptions 热更新系统设置并记录审计日志。
func (a *Admin) UpdateOptions(ctx context.Context, actor Actor, opts ports.SystemOptions) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if a.Options == nil {
		return shared.NewSafeError(shared.ErrInvalidRequest, "系统配置仓储未启用")
	}
	if strings.TrimSpace(opts.SiteName) == "" {
		opts.SiteName = "Relay Gateway"
	}
	if opts.RegisterGiftMicro < 0 {
		return shared.NewParamError("register_gift_micro", "注册体验金不能为负数")
	}
	if opts.RegisterIPLimitPerHr < 0 || opts.RegisterGiftMaxPerIP < 0 {
		return shared.NewParamError("register_ip_limit", "IP 限频参数不能为负数")
	}
	if opts.AffCommissionPermille < 0 || opts.AffCommissionPermille > 1000 {
		return shared.NewParamError("aff_commission_permille", "返利千分比必须在 0-1000 之间")
	}
	if opts.RegisterDefaultGroup > 0 {
		if _, err := a.Groups.GetByID(ctx, opts.RegisterDefaultGroup); err != nil {
			return shared.NewParamError("register_default_group_id", "默认分组不存在")
		}
	}
	if err := a.Options.SetOptions(ctx, opts); err != nil {
		return err
	}
	a.audit(ctx, actor, "system.options", "system", "options", map[string]any{
		"register_enabled":       opts.RegisterEnabled,
		"register_gift_micro":    opts.RegisterGiftMicro,
		"aff_commission_permille": opts.AffCommissionPermille,
	})
	return nil
}

// GenerateRedemptions 管理员批量生成卡密兑换码（单批 1..200）。
func (a *Admin) GenerateRedemptions(ctx context.Context, actor Actor, name string, count int, amountMicro money.MicroYuan) ([]ports.RedemptionCode, error) {
	if err := a.requireAdmin(actor); err != nil {
		return nil, err
	}
	if a.Redemptions == nil {
		return nil, shared.NewSafeError(shared.ErrInvalidRequest, "兑换码功能未启用")
	}
	if count <= 0 || count > 200 {
		return nil, shared.NewParamError("count", "单次生成数量需在 1 到 200 之间")
	}
	if amountMicro <= 0 {
		return nil, shared.NewParamError("amount_micro", "兑换码面额必须大于 0")
	}
	items := make([]ports.RedemptionCode, 0, count)
	for i := 0; i < count; i++ {
		raw := make([]byte, 12)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		items = append(items, ports.RedemptionCode{
			Name:        strings.TrimSpace(name),
			Code:        "rg-card-" + hex.EncodeToString(raw),
			AmountMicro: amountMicro,
			CreatedBy:   actor.CustomerID,
		})
	}
	created, err := a.Redemptions.CreateBatch(ctx, items)
	if err != nil {
		return nil, err
	}
	a.audit(ctx, actor, "redemption.generate", "redemption", fmt.Sprintf("batch(%d)", count), map[string]any{
		"name":         name,
		"count":        count,
		"amount_micro": amountMicro,
	})
	return created, nil
}

func (a *Admin) ListRedemptions(ctx context.Context, actor Actor, status string, limit, offset int) ([]ports.RedemptionCode, error) {
	if err := a.requireAdmin(actor); err != nil {
		return nil, err
	}
	if a.Redemptions == nil {
		return nil, nil
	}
	return a.Redemptions.List(ctx, status, limit, offset)
}

func (a *Admin) DisableRedemption(ctx context.Context, actor Actor, codeID int64) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if a.Redemptions == nil {
		return shared.NewSafeError(shared.ErrInvalidRequest, "兑换码功能未启用")
	}
	if err := a.Redemptions.Disable(ctx, codeID); err != nil {
		return err
	}
	a.audit(ctx, actor, "redemption.disable", "redemption", fmt.Sprintf("%d", codeID), map[string]any{})
	return nil
}

// RedeemCodeResult 兑换卡密结果。
type RedeemCodeResult struct {
	AmountMicro  money.MicroYuan `json:"amount_micro"`
	AmountYuan   string          `json:"amount_yuan"`
	BalanceMicro money.MicroYuan `json:"balance_micro"`
	BalanceYuan  string          `json:"balance_yuan"`
	AffReward    money.MicroYuan `json:"aff_reward_micro"`
}

// RedeemCode 客户使用兑换码充值并同步更新 Redis 实时余额（及推荐人返利）。
func (a *Admin) RedeemCode(ctx context.Context, actor Actor, code string) (RedeemCodeResult, error) {
	if actor.CustomerID <= 0 {
		return RedeemCodeResult{}, shared.NewSafeError(shared.ErrUnauthorized, "请先登录")
	}
	if a.Redemptions == nil {
		return RedeemCodeResult{}, shared.NewSafeError(shared.ErrInvalidRequest, "兑换码功能未启用")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return RedeemCodeResult{}, shared.NewParamError("code", "请输入兑换码")
	}
	opts := ports.DefaultSystemOptions()
	if a.Options != nil {
		if loaded, err := a.Options.GetOptions(ctx); err == nil {
			opts = loaded
		}
	}
	amt, after, invID, affReward, err := a.Redemptions.Redeem(ctx, code, actor.CustomerID, opts.AffEnabled, opts.AffCommissionPermille)
	if err != nil {
		return RedeemCodeResult{}, err
	}
	if a.Admission != nil {
		if _, cErr := a.Admission.Credit(ctx, actor.CustomerID, amt); cErr != nil {
			_ = a.Admission.SetBalance(ctx, actor.CustomerID, after)
		}
		if invID > 0 && affReward > 0 {
			if _, cErr := a.Admission.Credit(ctx, invID, affReward); cErr != nil {
				if invCust, gErr := a.Customers.GetByID(ctx, invID); gErr == nil {
					_ = a.Admission.SetBalance(ctx, invID, invCust.Balance)
				}
			}
		}
	}
	a.audit(ctx, actor, "customer.redeem", "customer", fmt.Sprintf("%d", actor.CustomerID), map[string]any{
		"amount_micro": amt,
		"balance_yuan": after.FormatYuan(),
		"inviter_id":   invID,
		"aff_reward":   affReward,
	})
	return RedeemCodeResult{
		AmountMicro:  amt,
		AmountYuan:   amt.FormatYuan(),
		BalanceMicro: after,
		BalanceYuan:  after.FormatYuan(),
		AffReward:    affReward,
	}, nil
}

// ChannelTestResult 渠道单模型真实测试响应（不包含 URL/明文 Key）。
type ChannelTestResult struct {
	OK           bool   `json:"ok"`
	Model        string `json:"model"`
	MappedModel  string `json:"mapped_model"`
	LatencyMS    int    `json:"latency_ms"`
	StatusCode   int    `json:"status_code"`
	ReplyPreview string `json:"reply_preview,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// TestChannelModel 对指定渠道发起一次低 token 真实模型调用，校验模型映射与真实延迟。
func (a *Admin) TestChannelModel(ctx context.Context, actor Actor, channelID int64, modelName string) (ChannelTestResult, error) {
	if err := a.requireAdmin(actor); err != nil {
		return ChannelTestResult{}, err
	}
	ch, err := a.Channels.GetByID(ctx, channelID)
	if err != nil {
		return ChannelTestResult{}, err
	}
	reqModel := strings.TrimSpace(modelName)
	if reqModel == "" {
		if len(ch.Models) > 0 {
			reqModel = ch.Models[0]
		} else {
			for k := range ch.ModelMapping {
				reqModel = k
				break
			}
		}
	}
	if reqModel == "" {
		switch ch.Protocol {
		case channel.ProtocolAnthropic:
			reqModel = "claude-sonnet-4-5"
		case channel.ProtocolGemini:
			reqModel = "gemini-2.5-flash"
		default:
			reqModel = "gpt-4o-mini"
		}
	}
	mappedModel := ch.ResolveModel(reqModel)

	var targetKind protocol.Kind
	var payload []byte
	switch ch.Protocol {
	case channel.ProtocolAnthropic:
		targetKind = protocol.KindAnthropicMessages
		payload, _ = json.Marshal(map[string]any{
			"model":      mappedModel,
			"max_tokens": 16,
			"messages":   []map[string]any{{"role": "user", "content": "hi"}},
		})
	case channel.ProtocolGemini:
		targetKind = protocol.KindGeminiGenerate
		payload, _ = json.Marshal(map[string]any{
			"contents":         []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
			"generationConfig": map[string]any{"maxOutputTokens": 16},
		})
	default:
		targetKind = protocol.KindOpenAIChat
		payload, _ = json.Marshal(map[string]any{
			"model":      mappedModel,
			"max_tokens": 16,
			"messages":   []map[string]any{{"role": "user", "content": "hi"}},
		})
	}

	started := time.Now()
	upRes, callErr := a.Upstream.Call(ctx, ports.UpstreamRequest{
		Channel:        ch,
		TargetProtocol: targetKind,
		TargetModel:    mappedModel,
		Payload:        payload,
		Stream:         false,
	}, nil)
	lat := int(time.Since(started).Milliseconds())

	if callErr != nil {
		msg := callErr.Error()
		if se, ok := callErr.(*shared.SafeError); ok {
			msg = se.Message
		}
		a.audit(ctx, actor, "channel.test", "channel", fmt.Sprintf("%d", channelID), map[string]any{
			"ok": false, "model": reqModel, "mapped_model": mappedModel, "latency_ms": lat,
		})
		return ChannelTestResult{
			OK:           false,
			Model:        reqModel,
			MappedModel:  mappedModel,
			LatencyMS:    lat,
			StatusCode:   upRes.StatusCode,
			ErrorMessage: msg,
		}, nil
	}
	_ = a.Channels.UpdateHealth(ctx, ch.ID, true, 0, nil)
	preview := string(upRes.Body)
	if len(preview) > 200 {
		preview = preview[:200] + "..."
	}
	a.audit(ctx, actor, "channel.test", "channel", fmt.Sprintf("%d", channelID), map[string]any{
		"ok": true, "model": reqModel, "mapped_model": mappedModel, "latency_ms": lat,
	})
	return ChannelTestResult{
		OK:           true,
		Model:        reqModel,
		MappedModel:  mappedModel,
		LatencyMS:    lat,
		StatusCode:   upRes.StatusCode,
		ReplyPreview: preview,
	}, nil
}
