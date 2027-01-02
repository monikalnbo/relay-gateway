package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Admin 管理用例：客户/分组/令牌/渠道统筹管理、敏感操作二次验密、C1 同步失效缓存、C2 Master Key 轮换、C5 SSRF 校验、审计。
type Admin struct {
	Customers   ports.CustomerRepository
	Tokens      ports.TokenRepository
	Groups      ports.GroupRepository
	Channels    ports.ChannelRepository
	Audit       ports.AuditRepository
	Options     ports.OptionsRepository
	Redemptions ports.RedemptionRepository
	Admission   ports.Admission
	Upstream    ports.Upstream
	Cipher      ports.KeyCipher
	Hasher      ports.PasswordHasher
	GiftMicro   money.MicroYuan
}

// Actor 发起操作的登录身份。
type Actor struct {
	CustomerID int64
	Role       customer.Role
	ClientIP   string
	RequestID  string
}

func (a *Admin) requireAdmin(actor Actor) error {
	if actor.Role != customer.RoleAdmin {
		return shared.NewSafeError(shared.ErrForbidden, "需要管理员权限")
	}
	return nil
}

func (a *Admin) verifyAdminPassword(ctx context.Context, actor Actor, password string) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if strings.TrimSpace(password) == "" {
		return shared.NewSafeError(shared.ErrUnauthorized, "敏感操作必须输入管理员密码确认")
	}
	c, err := a.Customers.GetByID(ctx, actor.CustomerID)
	if err != nil {
		return shared.NewSafeError(shared.ErrUnauthorized, "管理员身份校验失败")
	}
	if err := a.Hasher.Compare(c.PasswordHash, password); err != nil {
		return shared.NewSafeError(shared.ErrUnauthorized, "管理员密码错误")
	}
	return nil
}

func validatePasswordLength(pw string) error {
	if len(pw) < 6 || len(pw) > 72 {
		return shared.NewParamError("password", "密码长度必须在 6 到 72 字节之间")
	}
	return nil
}

func (a *Admin) invalidateCustomerCaches(ctx context.Context, customerID int64) {
	if a.Admission == nil {
		return
	}
	if cust, err := a.Customers.GetByID(ctx, customerID); err == nil {
		_ = a.Admission.SetCustomerVersion(ctx, customerID, cust.TokenVersion)
	}
	if toks, err := a.Tokens.ListByCustomer(ctx, customerID); err == nil {
		for _, t := range toks {
			_ = a.Admission.InvalidateToken(ctx, t.Prefix)
		}
	}
}

func (a *Admin) audit(ctx context.Context, actor Actor, action, targetType, targetID string, detail map[string]any) {
	if a.Audit == nil {
		return
	}
	b, _ := json.Marshal(detail)
	_ = a.Audit.Append(ctx, ports.AuditEntry{
		ActorID:    actor.CustomerID,
		ActorRole:  string(actor.Role),
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		DetailJSON: string(b),
		ClientIP:   actor.ClientIP,
		RequestID:  actor.RequestID,
		CreatedAt:  time.Now().UTC(),
	})
}

// CreateCustomerInput 创建客户输入（支持直接分配多分组与备注）。
type CreateCustomerInput struct {
	Name     string
	Email    string
	Password string
	Role     customer.Role
	GroupID  int64
	GroupIDs []int64
	Note     string
}

func (a *Admin) CreateCustomer(ctx context.Context, actor Actor, in CreateCustomerInput) (customer.Customer, error) {
	if err := a.requireAdmin(actor); err != nil {
		return customer.Customer{}, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return customer.Customer{}, shared.NewParamError("name", "用户名必填")
	}
	if err := validatePasswordLength(in.Password); err != nil {
		return customer.Customer{}, err
	}
	if in.Role == "" {
		in.Role = customer.RoleCustomer
	}
	if in.Role != customer.RoleCustomer && in.Role != customer.RoleAdmin {
		return customer.Customer{}, shared.NewParamError("role", "role 仅支持 customer|admin")
	}

	gids := uniqueInt64(in.GroupIDs)
	if in.GroupID > 0 {
		gids = uniqueInt64(append([]int64{in.GroupID}, gids...))
	}
	primaryGID := in.GroupID
	if primaryGID <= 0 && len(gids) > 0 {
		primaryGID = gids[0]
	}
	if len(gids) > 0 {
		groups, err := a.Groups.ListByIDs(ctx, gids)
		if err != nil || len(groups) != len(gids) {
			return customer.Customer{}, shared.NewParamError("group_ids", "包含不存在的分组")
		}
	}

	hash, err := a.Hasher.Hash(in.Password)
	if err != nil {
		return customer.Customer{}, err
	}
	gift := a.GiftMicro
	if gift < 0 {
		gift = money.SignupGift
	}
	email, err := validateEmail(in.Email, false)
	if err != nil {
		return customer.Customer{}, err
	}
	c, err := a.Customers.Create(ctx, customer.Customer{
		Name:         in.Name,
		Email:        email,
		PasswordHash: hash,
		Role:         in.Role,
		Balance:      gift,
		GroupID:      primaryGID,
		GroupIDs:     gids,
		Note:         strings.TrimSpace(in.Note),
		Status:       customer.StatusActive,
		TokenVersion: 1,
	}, gift)
	if err != nil {
		return customer.Customer{}, err
	}
	if len(gids) > 0 {
		if err := a.Customers.SetCustomerGroups(ctx, c.ID, gids, primaryGID, actor.CustomerID); err != nil {
			return customer.Customer{}, err
		}
		if refreshed, gErr := a.Customers.GetByID(ctx, c.ID); gErr == nil {
			c = refreshed
		}
	}
	if a.Admission != nil {
		_ = a.Admission.SetBalance(ctx, c.ID, c.Balance)
		_ = a.Admission.SetCustomerVersion(ctx, c.ID, c.TokenVersion)
	}
	a.audit(ctx, actor, "customer.create", "customer", fmt.Sprintf("%d", c.ID), map[string]any{
		"name":       c.Name,
		"role":       c.Role,
		"group_ids":  gids,
		"gift_micro": gift,
	})
	return c, nil
}

// SetCustomerGroups 统筹配置客户所属分组与主分组，并零窗口失效令牌缓存。
func (a *Admin) SetCustomerGroups(ctx context.Context, actor Actor, customerID int64, groupIDs []int64, primaryGroupID int64) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if _, err := a.Customers.GetByID(ctx, customerID); err != nil {
		return err
	}
	gids := uniqueInt64(groupIDs)
	if primaryGroupID > 0 {
		gids = uniqueInt64(append([]int64{primaryGroupID}, gids...))
	} else if len(gids) > 0 {
		primaryGroupID = gids[0]
	}
	if len(gids) > 0 {
		groups, err := a.Groups.ListByIDs(ctx, gids)
		if err != nil || len(groups) != len(gids) {
			return shared.NewParamError("group_ids", "包含不存在的分组")
		}
	}
	if err := a.Customers.SetCustomerGroups(ctx, customerID, gids, primaryGroupID, actor.CustomerID); err != nil {
		return err
	}
	a.invalidateCustomerCaches(ctx, customerID)
	a.audit(ctx, actor, "customer.groups", "customer", fmt.Sprintf("%d", customerID), map[string]any{
		"group_ids":        gids,
		"primary_group_id": primaryGroupID,
	})
	return nil
}

// BatchAssignGroup 批量给多个客户分配/增删分组（mode: replace|add|remove）。
func (a *Admin) BatchAssignGroup(ctx context.Context, actor Actor, customerIDs []int64, groupID int64, mode string) (int, error) {
	if err := a.requireAdmin(actor); err != nil {
		return 0, err
	}
	cids := uniqueInt64(customerIDs)
	if len(cids) == 0 || groupID <= 0 {
		return 0, shared.NewSafeError(shared.ErrInvalidRequest, "必须选择至少一个客户和有效分组")
	}
	if mode == "" {
		mode = "add"
	}
	if mode != "replace" && mode != "add" && mode != "remove" {
		return 0, shared.NewParamError("mode", "mode 仅支持 replace|add|remove")
	}
	if _, err := a.Groups.GetByID(ctx, groupID); err != nil {
		return 0, shared.NewParamError("group_id", "目标分组不存在")
	}
	updated := 0
	for _, cid := range cids {
		cust, err := a.Customers.GetByID(ctx, cid)
		if err != nil {
			continue
		}
		var next []int64
		var nextPrimary int64
		switch mode {
		case "replace":
			next = []int64{groupID}
			nextPrimary = groupID
		case "add":
			next = uniqueInt64(append(append([]int64(nil), cust.GroupIDs...), groupID))
			nextPrimary = cust.GroupID
			if nextPrimary <= 0 {
				nextPrimary = groupID
			}
		case "remove":
			for _, g := range cust.GroupIDs {
				if g != groupID {
					next = append(next, g)
				}
			}
			nextPrimary = cust.GroupID
			if nextPrimary == groupID {
				if len(next) > 0 {
					nextPrimary = next[0]
				} else {
					nextPrimary = 0
				}
			}
		}
		if err := a.Customers.SetCustomerGroups(ctx, cid, next, nextPrimary, actor.CustomerID); err != nil {
			return updated, err
		}
		a.invalidateCustomerCaches(ctx, cid)
		updated++
	}
	a.audit(ctx, actor, "customer.batch_group", "group", fmt.Sprintf("%d", groupID), map[string]any{
		"mode":         mode,
		"customer_ids": cids,
		"updated":      updated,
	})
	return updated, nil
}

// SetGroupMembers 从分组视角统一设置分组成员客户（零窗口生效）。
func (a *Admin) SetGroupMembers(ctx context.Context, actor Actor, groupID int64, customerIDs []int64) (int, error) {
	if err := a.requireAdmin(actor); err != nil {
		return 0, err
	}
	if _, err := a.Groups.GetByID(ctx, groupID); err != nil {
		return 0, err
	}
	cids := uniqueInt64(customerIDs)
	affected, err := a.Customers.SetGroupMembers(ctx, groupID, cids, actor.CustomerID)
	if err != nil {
		return 0, err
	}
	for _, cid := range affected {
		a.invalidateCustomerCaches(ctx, cid)
	}
	a.audit(ctx, actor, "group.members", "group", fmt.Sprintf("%d", groupID), map[string]any{
		"customer_ids": cids,
		"affected":     len(affected),
	})
	return len(affected), nil
}

// UpdateCustomerNote 更新客户备注。
func (a *Admin) UpdateCustomerNote(ctx context.Context, actor Actor, customerID int64, note string) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if err := a.Customers.UpdateNote(ctx, customerID, strings.TrimSpace(note)); err != nil {
		return err
	}
	a.audit(ctx, actor, "customer.update_note", "customer", fmt.Sprintf("%d", customerID), map[string]any{"note": strings.TrimSpace(note)})
	return nil
}

// ResetCustomerPassword 管理员重置客户密码并立即作废旧会话（递增 token_version）。
func (a *Admin) ResetCustomerPassword(ctx context.Context, actor Actor, customerID int64, newPassword string) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if err := validatePasswordLength(newPassword); err != nil {
		return err
	}
	hash, err := a.Hasher.Hash(newPassword)
	if err != nil {
		return err
	}
	if err := a.Customers.UpdatePasswordHash(ctx, customerID, hash); err != nil {
		return err
	}
	a.invalidateCustomerCaches(ctx, customerID)
	a.audit(ctx, actor, "customer.reset_password", "customer", fmt.Sprintf("%d", customerID), map[string]any{})
	return nil
}

// SetCustomerStatus 冻结/解冻客户；C1 同步递增 token_version 并失效 Redis 全部令牌缓存（零窗口）。
func (a *Admin) SetCustomerStatus(ctx context.Context, actor Actor, customerID int64, status customer.Status) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if status != customer.StatusActive && status != customer.StatusFrozen {
		return shared.NewParamError("status", "status 仅支持 active|frozen")
	}
	if status == customer.StatusFrozen && customerID == actor.CustomerID {
		return shared.NewSafeError(shared.ErrConflict, "禁止冻结当前正在操作的高权限管理员自身账号")
	}
	bump := status == customer.StatusFrozen
	if err := a.Customers.UpdateStatus(ctx, customerID, status, bump); err != nil {
		return err
	}
	a.invalidateCustomerCaches(ctx, customerID)
	a.audit(ctx, actor, "customer.status", "customer", fmt.Sprintf("%d", customerID), map[string]any{"status": status})
	return nil
}

// CreateToken 生成下游令牌（仅返回一次明文，库内只存 prefix + SHA-256 hash）。
// 安全红线：普通客户只能绑定自己所属分组（customer_groups），越权选未分配分组一律 403！
func (a *Admin) CreateToken(ctx context.Context, ownerID int64, name string, groupIDs []int64, concMax int, arrearsLimit int64, actor Actor) (token.Token, string, error) {
	if actor.Role != customer.RoleAdmin && actor.CustomerID != ownerID {
		return token.Token{}, "", shared.NewSafeError(shared.ErrForbidden, "无权为其他客户创建令牌")
	}
	if strings.TrimSpace(name) == "" {
		return token.Token{}, "", shared.NewParamError("name", "令牌名称必填")
	}
	if concMax < 0 {
		concMax = 0
	}
	if arrearsLimit < -1 {
		arrearsLimit = -1
	}

	owner, err := a.Customers.GetByID(ctx, ownerID)
	if err != nil {
		return token.Token{}, "", err
	}

	gids := uniqueInt64(groupIDs)
	if len(gids) == 0 {
		// 未指定时默认使用客户主分组/所属分组
		if len(owner.GroupIDs) > 0 {
			gids = uniqueInt64(owner.GroupIDs)
		} else if owner.GroupID > 0 {
			gids = []int64{owner.GroupID}
		}
	}
	if len(gids) == 0 {
		return token.Token{}, "", shared.NewParamError("group_ids", "当前账号尚未分配可用分组，请联系管理员分配")
	}

	// 普通客户强制校验分组归属，禁止套用未分配的低倍率/特权分组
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

	// 管理员给客户发令牌时，如该令牌包含新分组，顺便同步加入客户归属以便网关准入一致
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
			_ = a.Customers.SetCustomerGroups(ctx, ownerID, merged, primary, actor.CustomerID)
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
		CustomerID:        ownerID,
		Name:              strings.TrimSpace(name),
		Prefix:            prefix,
		Hash:              token.HashSecret(secret),
		GroupIDs:          gids,
		ConcurrencyMax:    concMax,
		ArrearsLimitMicro: arrearsLimit,
		Enabled:           true,
		QuotaLimitMicro:   -1,
	})
	if err != nil {
		return token.Token{}, "", err
	}
	a.audit(ctx, actor, "token.create", "token", fmt.Sprintf("%d", created.ID), map[string]any{
		"customer_id": ownerID,
		"prefix":      prefix,
		"group_ids":   created.GroupIDs,
	})
	return created, secret, nil
}

// UpdateToken 管理员调整单个令牌的名称、授权分组或并发/欠费覆盖，并同步失效 Redis 缓存。
func (a *Admin) UpdateToken(ctx context.Context, actor Actor, tokenID int64, name string, groupIDs []int64, concMax *int, arrearsLimit *int64) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	existing, err := a.Tokens.GetByID(ctx, tokenID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(name) != "" {
		existing.Name = strings.TrimSpace(name)
	}
	if groupIDs != nil {
		gids := uniqueInt64(groupIDs)
		if len(gids) == 0 {
			return shared.NewParamError("group_ids", "令牌至少需要绑定一个分组")
		}
		groups, err := a.Groups.ListByIDs(ctx, gids)
		if err != nil || len(groups) != len(gids) {
			return shared.NewParamError("group_ids", "包含不存在的分组")
		}
		existing.GroupIDs = gids
	}
	if concMax != nil {
		if *concMax < 0 {
			return shared.NewParamError("concurrency_max", "concurrency_max 不能小于 0")
		}
		existing.ConcurrencyMax = *concMax
	}
	if arrearsLimit != nil {
		if *arrearsLimit < -1 {
			return shared.NewParamError("arrears_limit_micro", "arrears_limit_micro 不能小于 -1")
		}
		existing.ArrearsLimitMicro = *arrearsLimit
	}
	if err := a.Tokens.Update(ctx, existing); err != nil {
		return err
	}
	if a.Admission != nil {
		_ = a.Admission.InvalidateToken(ctx, existing.Prefix)
	}
	a.audit(ctx, actor, "token.update", "token", fmt.Sprintf("%d", tokenID), map[string]any{
		"group_ids":           existing.GroupIDs,
		"concurrency_max":     existing.ConcurrencyMax,
		"arrears_limit_micro": existing.ArrearsLimitMicro,
	})
	return nil
}

// RevokeToken C1: 吊销令牌并同步失效 Redis 缓存（零窗口）。
func (a *Admin) RevokeToken(ctx context.Context, actor Actor, tokenID int64) error {
	tok, err := a.Tokens.GetByID(ctx, tokenID)
	if err != nil {
		return shared.NewSafeError(shared.ErrNotFound, "令牌不存在")
	}
	if actor.Role != customer.RoleAdmin && tok.CustomerID != actor.CustomerID {
		return shared.NewSafeError(shared.ErrNotFound, "令牌不存在")
	}
	prefix, _, err := a.Tokens.Revoke(ctx, tokenID)
	if err != nil {
		return err
	}
	if a.Admission != nil {
		_ = a.Admission.InvalidateToken(ctx, prefix)
	}
	a.audit(ctx, actor, "token.revoke", "token", fmt.Sprintf("%d", tokenID), map[string]any{
		"customer_id": tok.CustomerID,
		"prefix":      prefix,
	})
	return nil
}

// CreateGroup 创建分组。
func (a *Admin) CreateGroup(ctx context.Context, actor Actor, g group.Group) (group.Group, error) {
	if err := a.requireAdmin(actor); err != nil {
		return group.Group{}, err
	}
	g.Name = strings.TrimSpace(g.Name)
	g.Description = strings.TrimSpace(g.Description)
	if g.Name == "" || g.PriceRatioPermille <= 0 || g.ConcurrencyMax <= 0 || g.ArrearsLimitMicro < 0 {
		return group.Group{}, shared.NewSafeError(shared.ErrInvalidRequest, "分组参数不合法")
	}
	if g.DefaultMaxTokens <= 0 {
		g.DefaultMaxTokens = 4096
	}
	created, err := a.Groups.Create(ctx, g)
	if err != nil {
		return group.Group{}, err
	}
	a.audit(ctx, actor, "group.create", "group", fmt.Sprintf("%d", created.ID), map[string]any{"name": created.Name})
	return created, nil
}

// UpdateGroup 更新分组。
func (a *Admin) UpdateGroup(ctx context.Context, actor Actor, g group.Group) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if g.PriceRatioPermille <= 0 || g.ConcurrencyMax <= 0 || g.ArrearsLimitMicro < 0 {
		return shared.NewSafeError(shared.ErrInvalidRequest, "分组参数不合法")
	}
	if g.DefaultMaxTokens <= 0 {
		g.DefaultMaxTokens = 4096
	}
	g.Name = strings.TrimSpace(g.Name)
	g.Description = strings.TrimSpace(g.Description)
	if err := a.Groups.Update(ctx, g); err != nil {
		return err
	}
	a.audit(ctx, actor, "group.update", "group", fmt.Sprintf("%d", g.ID), map[string]any{
		"price_ratio_permille": g.PriceRatioPermille,
		"concurrency_max":      g.ConcurrencyMax,
		"arrears_limit_micro":  g.ArrearsLimitMicro,
		"default_max_tokens":   g.DefaultMaxTokens,
	})
	return nil
}

// ReplaceGroupModels 设置分组模型及整数微元费率。
func (a *Admin) ReplaceGroupModels(ctx context.Context, actor Actor, groupID int64, models []group.ModelRate) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	for _, m := range models {
		if strings.TrimSpace(m.ModelID) == "" || m.InputMicroPerMillion < 0 || m.OutputMicroPerMillion < 0 {
			return shared.NewSafeError(shared.ErrInvalidRequest, "模型 ID 与费率不合法")
		}
	}
	if err := a.Groups.ReplaceModels(ctx, groupID, models); err != nil {
		return err
	}
	a.audit(ctx, actor, "group.models", "group", fmt.Sprintf("%d", groupID), map[string]any{"count": len(models)})
	return nil
}

// ReplaceGroupChannels 绑定分组渠道池（硬规则：禁止把 supports_usage=false 的渠道加入正式分组）。
func (a *Admin) ReplaceGroupChannels(ctx context.Context, actor Actor, groupID int64, channelIDs []int64) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	ids := uniqueInt64(channelIDs)
	if len(ids) > 0 {
		chs, err := a.Channels.ListByIDs(ctx, ids)
		if err != nil || len(chs) != len(ids) {
			return shared.NewParamError("channel_ids", "包含不存在的渠道")
		}
		for _, ch := range chs {
			if !ch.SupportsUsage {
				return shared.NewSafeError(shared.ErrInvalidRequest, fmt.Sprintf("渠道 %q 不支持返回 usage，禁止加入正式计费分组", ch.Name))
			}
		}
	}
	if err := a.Groups.ReplaceChannels(ctx, groupID, ids); err != nil {
		return err
	}
	a.audit(ctx, actor, "group.channels", "group", fmt.Sprintf("%d", groupID), map[string]any{"channel_ids": ids})
	return nil
}

// CreateChannelInput 创建渠道输入。
type CreateChannelInput struct {
	Name          string
	Protocol      channel.Protocol
	BaseURL       string
	APIKey        string
	Models        []string
	Weight        int
	ModelMapping  map[string]string
	SupportsUsage bool
	Priority      int
}

// CreateChannel C5 强制 SSRF 校验并加密存储上游密钥。
func (a *Admin) CreateChannel(ctx context.Context, actor Actor, in CreateChannelInput) (channel.Channel, error) {
	if err := a.requireAdmin(actor); err != nil {
		return channel.Channel{}, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || (in.Protocol != channel.ProtocolAnthropic && in.Protocol != channel.ProtocolOpenAI && in.Protocol != channel.ProtocolGemini) {
		return channel.Channel{}, shared.NewSafeError(shared.ErrInvalidRequest, "渠道名称或协议不合法")
	}
	if strings.TrimSpace(in.APIKey) == "" {
		return channel.Channel{}, shared.NewParamError("api_key", "上游密钥必填")
	}
	if err := a.Upstream.ValidateBaseURL(ctx, in.BaseURL); err != nil {
		return channel.Channel{}, err
	}
	rawKey := []byte(in.APIKey)
	defer clearBytes(rawKey)
	ver, enc, err := a.Cipher.Encrypt(rawKey)
	if err != nil {
		return channel.Channel{}, err
	}
	prio := in.Priority
	if prio <= 0 {
		prio = 100
	}
	weight := in.Weight
	if weight <= 0 {
		weight = 10
	}
	created, err := a.Channels.Create(ctx, channel.Channel{
		Name:          in.Name,
		Protocol:      in.Protocol,
		BaseURL:       strings.TrimRight(strings.TrimSpace(in.BaseURL), "/"),
		Models:        in.Models,
		Weight:        weight,
		ModelMapping:  in.ModelMapping,
		SupportsUsage: in.SupportsUsage,
		Healthy:       true,
		Priority:      prio,
		KeyVersion:    ver,
		EncryptedKey:  enc,
	})
	if err != nil {
		return channel.Channel{}, err
	}
	a.audit(ctx, actor, "channel.create", "channel", fmt.Sprintf("%d", created.ID), map[string]any{
		"name":           created.Name,
		"protocol":       created.Protocol,
		"supports_usage": created.SupportsUsage,
		"weight":         created.Weight,
		"key_version":    created.KeyVersion,
	})
	created.EncryptedKey = nil
	return created, nil
}

// UpdateChannel 修改渠道（修改 base_url 须二次验证管理员密码并校验 SSRF；禁止将已绑定正式分组的渠道降级为 supports_usage=false）。
func (a *Admin) UpdateChannel(ctx context.Context, actor Actor, ch channel.Channel, adminPassword string) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	existing, err := a.Channels.GetByID(ctx, ch.ID)
	if err != nil {
		return err
	}
	if ch.BaseURL != "" && strings.TrimRight(strings.TrimSpace(ch.BaseURL), "/") != existing.BaseURL {
		if err := a.verifyAdminPassword(ctx, actor, adminPassword); err != nil {
			return err
		}
		if err := a.Upstream.ValidateBaseURL(ctx, ch.BaseURL); err != nil {
			return err
		}
		existing.BaseURL = strings.TrimRight(strings.TrimSpace(ch.BaseURL), "/")
	}
	if !ch.SupportsUsage && existing.SupportsUsage {
		if gids, err := a.Channels.ListGroupsForChannel(ctx, existing.ID); err == nil && len(gids) > 0 {
			return shared.NewSafeError(shared.ErrInvalidRequest, "渠道仍绑定在正式计费分组中，请先从分组移除再关闭 supports_usage")
		}
	}
	if ch.Name != "" {
		existing.Name = strings.TrimSpace(ch.Name)
	}
	if ch.Priority > 0 {
		existing.Priority = ch.Priority
	}
	if ch.Weight > 0 {
		existing.Weight = ch.Weight
	}
	if ch.ModelMapping != nil {
		existing.ModelMapping = ch.ModelMapping
	}
	existing.SupportsUsage = ch.SupportsUsage
	if ch.Models != nil {
		existing.Models = ch.Models
	}
	if err := a.Channels.Update(ctx, existing); err != nil {
		return err
	}
	a.audit(ctx, actor, "channel.update", "channel", fmt.Sprintf("%d", existing.ID), map[string]any{
		"name":           existing.Name,
		"supports_usage": existing.SupportsUsage,
		"weight":         existing.Weight,
	})
	return nil
}

// ProbeChannel 手动触发渠道低成本探针测活。
func (a *Admin) ProbeChannel(ctx context.Context, actor Actor, channelID int64) (bool, string, error) {
	if err := a.requireAdmin(actor); err != nil {
		return false, "", err
	}
	ch, err := a.Channels.GetByID(ctx, channelID)
	if err != nil {
		return false, "", err
	}
	if err := a.Upstream.Probe(ctx, ch); err != nil {
		next := time.Now().UTC().Add(30 * time.Second)
		_ = a.Channels.UpdateHealth(ctx, ch.ID, false, ch.ConsecutiveFailures+1, &next)
		a.audit(ctx, actor, "channel.probe", "channel", fmt.Sprintf("%d", ch.ID), map[string]any{"healthy": false})
		return false, err.Error(), nil
	}
	_ = a.Channels.UpdateHealth(ctx, ch.ID, true, 0, nil)
	a.audit(ctx, actor, "channel.probe", "channel", fmt.Sprintf("%d", ch.ID), map[string]any{"healthy": true})
	return true, "ok", nil
}

// SetChannelHealth 管理员手动切换渠道健康状态 / 解除熔断。
func (a *Admin) SetChannelHealth(ctx context.Context, actor Actor, channelID int64, healthy bool) error {
	if err := a.requireAdmin(actor); err != nil {
		return err
	}
	if _, err := a.Channels.GetByID(ctx, channelID); err != nil {
		return err
	}
	var until *time.Time
	fails := 0
	if !healthy {
		fails = 1
		t := time.Now().UTC().Add(24 * time.Hour)
		until = &t
	}
	if err := a.Channels.UpdateHealth(ctx, channelID, healthy, fails, until); err != nil {
		return err
	}
	a.audit(ctx, actor, "channel.health", "channel", fmt.Sprintf("%d", channelID), map[string]any{"healthy": healthy})
	return nil
}

// RotateChannelKey 轮换单个渠道上游密钥（须管理员密码确认）。
func (a *Admin) RotateChannelKey(ctx context.Context, actor Actor, channelID int64, newAPIKey, adminPassword string) error {
	if err := a.verifyAdminPassword(ctx, actor, adminPassword); err != nil {
		return err
	}
	if strings.TrimSpace(newAPIKey) == "" {
		return shared.NewParamError("api_key", "新上游密钥必填")
	}
	raw := []byte(newAPIKey)
	defer clearBytes(raw)
	ver, enc, err := a.Cipher.Encrypt(raw)
	if err != nil {
		return err
	}
	if err := a.Channels.UpdateEncryptedKey(ctx, channelID, ver, enc); err != nil {
		return err
	}
	a.audit(ctx, actor, "channel.rotate_key", "channel", fmt.Sprintf("%d", channelID), map[string]any{"key_version": ver})
	return nil
}

// RotateMasterKey C2 安全轮换 Master Key：先校验持久化路径可写 → 生成新版本 → 双解重加密 → 全部校验通过后再切主版本。
func (a *Admin) RotateMasterKey(ctx context.Context, actor Actor, adminPassword string) (int, int, error) {
	if err := a.verifyAdminPassword(ctx, actor, adminPassword); err != nil {
		return 0, 0, err
	}
	if err := a.Cipher.VerifyWritable(); err != nil {
		return 0, 0, shared.NewSafeError(shared.ErrConflict, "密钥文件目录不可写（请检查 secrets 目录挂载权限），已中止轮换以防密文无法落盘")
	}
	newVer, err := a.Cipher.BeginRotation()
	if err != nil {
		return 0, 0, err
	}
	rows, err := a.Channels.ListAllEncryptedKeys(ctx)
	if err != nil {
		return 0, 0, err
	}
	updated := make([]ports.ChannelSecretRow, 0, len(rows))
	for _, row := range rows {
		plain, err := a.Cipher.Decrypt(row.KeyVersion, row.EncryptedKey)
		if err != nil {
			return 0, 0, fmt.Errorf("decrypt channel %d v%d failed: %w", row.ChannelID, row.KeyVersion, err)
		}
		ver, reEnc, err := a.Cipher.Encrypt(plain)
		clearBytes(plain)
		if err != nil {
			return 0, 0, err
		}
		verifyPlain, err := a.Cipher.Decrypt(ver, reEnc)
		clearBytes(verifyPlain)
		if err != nil {
			return 0, 0, fmt.Errorf("verify re-encrypted channel %d failed: %w", row.ChannelID, err)
		}
		updated = append(updated, ports.ChannelSecretRow{
			ChannelID:    row.ChannelID,
			KeyVersion:   ver,
			EncryptedKey: reEnc,
		})
	}
	if len(updated) > 0 {
		if err := a.Channels.BatchUpdateEncryptedKeys(ctx, updated); err != nil {
			return 0, 0, err
		}
	}
	if err := a.Cipher.CommitRotation(newVer); err != nil {
		return 0, 0, err
	}
	a.audit(ctx, actor, "master_key.rotate", "system", "master_key", map[string]any{
		"new_version":      newVer,
		"reencrypted_rows": len(updated),
	})
	return newVer, len(updated), nil
}

func uniqueInt64(in []int64) []int64 {
	seen := make(map[int64]bool, len(in))
	out := make([]int64, 0, len(in))
	for _, id := range in {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func clearBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
