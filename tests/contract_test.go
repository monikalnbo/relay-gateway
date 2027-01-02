package tests

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/admin"
	"github.com/monikalnbo/relay-gateway/internal/application/gateway"
	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/application/recharge"
	"github.com/monikalnbo/relay-gateway/internal/application/settlement"
	"github.com/monikalnbo/relay-gateway/internal/application/worker"
	"github.com/monikalnbo/relay-gateway/internal/domain/billing"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/domain/token"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/config"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/crypto"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/queue"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/upstream"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/console"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/httpapi"
	"github.com/monikalnbo/relay-gateway/internal/observability"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// ---------------------------------------------------------------------------
// In-memory test fakes strictly implementing application/ports
// ---------------------------------------------------------------------------

type memStore struct {
	mu             sync.Mutex
	nextCustID     int64
	nextTokID      int64
	nextGrpID      int64
	nextChID       int64
	nextLedgerID   int64
	nextAuditID    int64
	nextRedempID   int64
	customers      map[int64]customer.Customer
	tokens         map[int64]token.Token
	groups         map[int64]group.Group
	channels       map[int64]channel.Channel
	redemptions    map[int64]ports.RedemptionCode
	opts           ports.SystemOptions
	settled        map[string]bool
	ledger         []ports.LedgerItem
	bills          []ports.CallRecord
	routes         map[string]ports.ResponseRoute
	audits         []ports.AuditEntry
	monthsCreated  []string
	failNextLedger error
}

func newMemStore() *memStore {
	return &memStore{
		nextCustID:   1,
		nextTokID:    1,
		nextGrpID:    1,
		nextChID:     1,
		nextLedgerID: 1,
		nextAuditID:  1,
		nextRedempID: 1,
		customers:    map[int64]customer.Customer{},
		tokens:       map[int64]token.Token{},
		groups:       map[int64]group.Group{},
		channels:     map[int64]channel.Channel{},
		redemptions:  map[int64]ports.RedemptionCode{},
		opts:         ports.DefaultSystemOptions(),
		settled:      map[string]bool{},
		routes:       map[string]ports.ResponseRoute{},
	}
}

func (m *memStore) AppendConsumption(ctx context.Context, id requestid.ID, customerID int64, cost money.MicroYuan, isEstimated bool, note string) (money.MicroYuan, error) {
	return m.AppendConsumptionForToken(ctx, id, customerID, 0, cost, isEstimated, note)
}

func (m *memStore) AppendConsumptionForToken(ctx context.Context, id requestid.ID, customerID, tokenID int64, cost money.MicroYuan, isEstimated bool, note string) (money.MicroYuan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNextLedger != nil {
		err := m.failNextLedger
		m.failNextLedger = nil
		return 0, err
	}
	if m.settled[id.String()] {
		return 0, shared.ErrDuplicate
	}
	c, ok := m.customers[customerID]
	if !ok {
		return 0, shared.ErrNotFound
	}
	m.settled[id.String()] = true
	c.Balance = c.Balance.Sub(cost)
	m.customers[customerID] = c
	if tokenID > 0 {
		if tk, ok := m.tokens[tokenID]; ok {
			tk.UsedMicro += cost
			now := time.Now().UTC()
			tk.LastUsedAt = &now
			m.tokens[tokenID] = tk
		}
	}
	m.ledger = append(m.ledger, ports.LedgerItem{
		ID: m.nextLedgerID, RequestID: id.String(), CustomerID: customerID,
		Kind: "consumption", Amount: -cost, BalanceAfter: c.Balance, IsEstimated: isEstimated, Note: note, CreatedAt: time.Now().UTC(),
	})
	m.nextLedgerID++
	return c.Balance, nil
}

func (m *memStore) AppendCredit(ctx context.Context, customerID int64, amount money.MicroYuan, kind, note string, operatorID int64) (money.MicroYuan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[customerID]
	if !ok {
		return 0, shared.ErrNotFound
	}
	c.Balance = c.Balance.Add(amount)
	m.customers[customerID] = c
	m.ledger = append(m.ledger, ports.LedgerItem{
		ID: m.nextLedgerID, CustomerID: customerID, Kind: kind, Amount: amount,
		BalanceAfter: c.Balance, Note: note, OperatorID: operatorID, CreatedAt: time.Now().UTC(),
	})
	m.nextLedgerID++
	return c.Balance, nil
}

func (m *memStore) ListLedger(ctx context.Context, customerID int64, limit, offset int) ([]ports.LedgerItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ports.LedgerItem
	for _, it := range m.ledger {
		if it.CustomerID == customerID {
			out = append(out, it)
		}
	}
	return out, nil
}

func (m *memStore) InsertCallRecord(ctx context.Context, rec ports.CallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bills = append(m.bills, rec)
	return nil
}

func (m *memStore) ListBills(ctx context.Context, customerID int64, status string, limit, offset int) ([]ports.CallRecord, error) {
	return m.SearchBills(ctx, ports.BillFilter{CustomerID: customerID, Status: status, Limit: limit, Offset: offset})
}

func (m *memStore) SearchBills(ctx context.Context, f ports.BillFilter) ([]ports.CallRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ports.CallRecord
	for _, b := range m.bills {
		if (f.CustomerID == 0 || b.CustomerID == f.CustomerID) &&
			(f.GroupID == 0 || b.GroupID == f.GroupID) &&
			(f.Status == "" || b.Status == f.Status) &&
			(f.Model == "" || b.Model == f.Model) &&
			(f.RequestID == "" || b.RequestID == f.RequestID) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (m *memStore) GetBillByRequestID(ctx context.Context, customerID int64, reqID string) (ports.CallRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range m.bills {
		if b.CustomerID == customerID && b.RequestID == reqID {
			return b, nil
		}
	}
	return ports.CallRecord{}, shared.ErrNotFound
}

func (m *memStore) EnsureMonthlyPartitions(ctx context.Context, months []time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range months {
		key := fmt.Sprintf("call_records_%04d_%02d", t.Year(), t.Month())
		found := false
		for _, e := range m.monthsCreated {
			if e == key {
				found = true
				break
			}
		}
		if !found {
			m.monthsCreated = append(m.monthsCreated, key)
		}
	}
	return nil
}

func (m *memStore) DefaultPartitionCount(ctx context.Context) (int64, error) { return 0, nil }

func (m *memStore) GetByID(ctx context.Context, id int64) (customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return customer.Customer{}, shared.ErrNotFound
	}
	return c, nil
}

func (m *memStore) GetByName(ctx context.Context, name string) (customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.customers {
		if c.Name == name {
			return c, nil
		}
	}
	return customer.Customer{}, shared.ErrNotFound
}

func (m *memStore) GetByLogin(ctx context.Context, identifier string) (customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := strings.TrimSpace(identifier)
	low := strings.ToLower(id)
	for _, c := range m.customers {
		if c.Name == id || (c.Email != "" && strings.ToLower(c.Email) == low) {
			return c, nil
		}
	}
	return customer.Customer{}, shared.ErrNotFound
}

func (m *memStore) GetByAffCode(ctx context.Context, code string) (customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cCode := strings.ToUpper(strings.TrimSpace(code))
	for _, c := range m.customers {
		if c.AffCode != "" && strings.ToUpper(c.AffCode) == cCode {
			return c, nil
		}
	}
	return customer.Customer{}, shared.ErrNotFound
}

func (m *memStore) ListInvited(ctx context.Context, inviterID int64, limit int) ([]customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []customer.Customer
	for _, c := range m.customers {
		if c.InviterID != nil && *c.InviterID == inviterID {
			out = append(out, c)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memStore) Create(ctx context.Context, c customer.Customer, gift money.MicroYuan) (customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ex := range m.customers {
		if strings.EqualFold(ex.Name, c.Name) || (c.Email != "" && strings.EqualFold(ex.Email, c.Email)) {
			return customer.Customer{}, shared.NewSafeError(shared.ErrConflict, "用户名或邮箱已存在")
		}
	}
	c.ID = m.nextCustID
	m.nextCustID++
	c.Balance = gift
	if c.TokenVersion == 0 {
		c.TokenVersion = 1
	}
	if c.AffCode == "" {
		c.AffCode = fmt.Sprintf("RG%06d", c.ID)
	}
	c.CreatedAt = time.Now().UTC()
	m.customers[c.ID] = c
	if c.InviterID != nil && *c.InviterID > 0 {
		if inv, ok := m.customers[*c.InviterID]; ok {
			inv.InvitedCount++
			m.customers[*c.InviterID] = inv
		}
	}
	return c, nil
}

func (m *memStore) List(ctx context.Context) ([]customer.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]customer.Customer, 0, len(m.customers))
	for _, c := range m.customers {
		out = append(out, c)
	}
	return out, nil
}

func (m *memStore) UpdateStatus(ctx context.Context, id int64, status customer.Status, bump bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return shared.ErrNotFound
	}
	c.Status = status
	if bump {
		c.TokenVersion++
	}
	m.customers[id] = c
	return nil
}

func (m *memStore) UpdatePasswordHash(ctx context.Context, id int64, passwordHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return shared.ErrNotFound
	}
	c.PasswordHash = passwordHash
	c.TokenVersion++
	m.customers[id] = c
	return nil
}

func (m *memStore) UpdateNote(ctx context.Context, id int64, note string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return shared.ErrNotFound
	}
	c.Note = note
	m.customers[id] = c
	return nil
}

func (m *memStore) UpdateGroup(ctx context.Context, id, gid int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return shared.ErrNotFound
	}
	c.GroupID = gid
	c.TokenVersion++
	m.customers[id] = c
	return nil
}

func (m *memStore) SetCustomerGroups(ctx context.Context, customerID int64, groupIDs []int64, primaryGroupID int64, assignedBy int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[customerID]
	if !ok {
		return shared.ErrNotFound
	}
	c.GroupIDs = append([]int64(nil), groupIDs...)
	c.GroupID = primaryGroupID
	c.TokenVersion++
	m.customers[customerID] = c
	return nil
}

func (m *memStore) ListCustomerIDsByGroup(ctx context.Context, groupID int64) ([]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []int64
	for _, c := range m.customers {
		if c.BelongsToGroup(groupID) {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}

func (m *memStore) SetGroupMembers(ctx context.Context, groupID int64, customerIDs []int64, assignedBy int64) ([]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[int64]bool{}
	for _, id := range customerIDs {
		want[id] = true
	}
	var affected []int64
	for id, c := range m.customers {
		had := c.BelongsToGroup(groupID)
		should := want[id]
		if had == should {
			continue
		}
		affected = append(affected, id)
		var next []int64
		for _, g := range c.GroupIDs {
			if g != groupID {
				next = append(next, g)
			}
		}
		if should {
			next = append(next, groupID)
		}
		c.GroupIDs = next
		if c.GroupID == groupID && !should {
			if len(next) > 0 {
				c.GroupID = next[0]
			} else {
				c.GroupID = 0
			}
		} else if c.GroupID == 0 && len(next) > 0 {
			c.GroupID = next[0]
		}
		c.TokenVersion++
		m.customers[id] = c
	}
	return affected, nil
}

func (m *memStore) SetSyncDirty(ctx context.Context, id int64, dirty bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return shared.ErrNotFound
	}
	c.SyncDirty = dirty
	m.customers[id] = c
	return nil
}

func (m *memStore) UpdateProfile(ctx context.Context, id int64, note, email string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.customers[id]
	if !ok {
		return shared.ErrNotFound
	}
	if email != "" {
		for otherID, ex := range m.customers {
			if otherID != id && strings.EqualFold(ex.Email, email) {
				return shared.NewSafeError(shared.ErrConflict, "邮箱已被占用")
			}
		}
	}
	c.Note = note
	c.Email = email
	m.customers[id] = c
	return nil
}

func (m *memStore) GrantAffReward(ctx context.Context, inviterID int64, amount money.MicroYuan, note string, fromCustomerID int64) (money.MicroYuan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.customers[inviterID]
	if !ok {
		return 0, shared.ErrNotFound
	}
	inv.Balance = inv.Balance.Add(amount)
	inv.AffTotal = inv.AffTotal.Add(amount)
	if inv.Status != customer.StatusFrozen && !inv.Balance.Negative() {
		inv.Status = customer.StatusActive
	}
	m.customers[inviterID] = inv
	m.ledger = append(m.ledger, ports.LedgerItem{
		ID: m.nextLedgerID, CustomerID: inviterID, Kind: "aff_reward", Amount: amount,
		BalanceAfter: inv.Balance, Note: note, OperatorID: fromCustomerID, CreatedAt: time.Now().UTC(),
	})
	m.nextLedgerID++
	return inv.Balance, nil
}

func (m *memStore) CountRegisterGiftsByIPSince(ctx context.Context, ip string, since time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cnt := 0
	for _, a := range m.audits {
		if a.Action == "customer.register" && a.ClientIP == ip && !a.CreatedAt.Before(since) {
			var det map[string]any
			if json.Unmarshal([]byte(a.DetailJSON), &det) == nil {
				if gm, ok := det["gift_micro"].(float64); ok && gm > 0 {
					cnt++
				}
			}
		}
	}
	return cnt, nil
}

// TokenRepository adapter
type memTokens struct{ s *memStore }

func (t memTokens) GetByPrefix(ctx context.Context, p string) (token.Token, error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	for _, tk := range t.s.tokens {
		if tk.Prefix == p {
			return tk, nil
		}
	}
	return token.Token{}, shared.ErrNotFound
}
func (t memTokens) GetByID(ctx context.Context, id int64) (token.Token, error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	tk, ok := t.s.tokens[id]
	if !ok {
		return token.Token{}, shared.ErrNotFound
	}
	return tk, nil
}
func (t memTokens) ListByCustomer(ctx context.Context, cid int64) ([]token.Token, error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	var out []token.Token
	for _, tk := range t.s.tokens {
		if tk.CustomerID == cid {
			out = append(out, tk)
		}
	}
	return out, nil
}
func (t memTokens) Create(ctx context.Context, tk token.Token) (token.Token, error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	tk.ID = t.s.nextTokID
	t.s.nextTokID++
	tk.CreatedAt = time.Now().UTC()
	t.s.tokens[tk.ID] = tk
	return tk, nil
}
func (t memTokens) Update(ctx context.Context, tk token.Token) error {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	t.s.tokens[tk.ID] = tk
	return nil
}
func (t memTokens) Revoke(ctx context.Context, id int64) (string, int64, error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	tk, ok := t.s.tokens[id]
	if !ok {
		return "", 0, shared.ErrNotFound
	}
	tk.Revoked = true
	now := time.Now().UTC()
	tk.RevokedAt = &now
	t.s.tokens[id] = tk
	return tk.Prefix, tk.CustomerID, nil
}
func (t memTokens) TouchLastUsed(ctx context.Context, id int64, at time.Time) error { return nil }

// GroupRepository adapter
type memGroups struct{ s *memStore }

func (g memGroups) GetByID(ctx context.Context, id int64) (group.Group, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	gr, ok := g.s.groups[id]
	if !ok {
		return group.Group{}, shared.ErrNotFound
	}
	return gr, nil
}
func (g memGroups) List(ctx context.Context) ([]group.Group, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	var out []group.Group
	for _, gr := range g.s.groups {
		out = append(out, gr)
	}
	return out, nil
}
func (g memGroups) ListByIDs(ctx context.Context, ids []int64) ([]group.Group, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	var out []group.Group
	for _, id := range ids {
		if gr, ok := g.s.groups[id]; ok {
			out = append(out, gr)
		}
	}
	return out, nil
}
func (g memGroups) Create(ctx context.Context, gr group.Group) (group.Group, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	gr.ID = g.s.nextGrpID
	g.s.nextGrpID++
	g.s.groups[gr.ID] = gr
	return gr, nil
}
func (g memGroups) Update(ctx context.Context, gr group.Group) error {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	g.s.groups[gr.ID] = gr
	return nil
}
func (g memGroups) ReplaceModels(ctx context.Context, gid int64, ms []group.ModelRate) error {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	gr := g.s.groups[gid]
	gr.Models = ms
	g.s.groups[gid] = gr
	return nil
}
func (g memGroups) ReplaceChannels(ctx context.Context, gid int64, cids []int64) error {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	gr := g.s.groups[gid]
	gr.ChannelIDs = cids
	g.s.groups[gid] = gr
	return nil
}

// ChannelRepository adapter
type memChannels struct{ s *memStore }

func (c memChannels) GetByID(ctx context.Context, id int64) (channel.Channel, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	ch, ok := c.s.channels[id]
	if !ok {
		return channel.Channel{}, shared.ErrNotFound
	}
	return ch, nil
}
func (c memChannels) List(ctx context.Context) ([]channel.Channel, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	var out []channel.Channel
	for _, ch := range c.s.channels {
		out = append(out, ch)
	}
	return out, nil
}
func (c memChannels) ListByIDs(ctx context.Context, ids []int64) ([]channel.Channel, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	var out []channel.Channel
	for _, id := range ids {
		if ch, ok := c.s.channels[id]; ok {
			out = append(out, ch)
		}
	}
	return out, nil
}
func (c memChannels) Create(ctx context.Context, ch channel.Channel) (channel.Channel, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	ch.ID = c.s.nextChID
	c.s.nextChID++
	c.s.channels[ch.ID] = ch
	return ch, nil
}
func (c memChannels) Update(ctx context.Context, ch channel.Channel) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.s.channels[ch.ID] = ch
	return nil
}
func (c memChannels) UpdateEncryptedKey(ctx context.Context, id int64, ver int, enc []byte) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	ch := c.s.channels[id]
	ch.KeyVersion = ver
	ch.EncryptedKey = enc
	c.s.channels[id] = ch
	return nil
}
func (c memChannels) UpdateHealth(ctx context.Context, id int64, healthy bool, fails int, cd *time.Time) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	ch := c.s.channels[id]
	ch.Healthy = healthy
	ch.ConsecutiveFailures = fails
	ch.CooldownUntil = cd
	c.s.channels[id] = ch
	return nil
}
func (c memChannels) ListGroupsForChannel(ctx context.Context, channelID int64) ([]int64, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	var out []int64
	for _, gr := range c.s.groups {
		for _, cid := range gr.ChannelIDs {
			if cid == channelID {
				out = append(out, gr.ID)
				break
			}
		}
	}
	return out, nil
}
func (c memChannels) ListAllEncryptedKeys(ctx context.Context) ([]ports.ChannelSecretRow, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	var out []ports.ChannelSecretRow
	for _, ch := range c.s.channels {
		out = append(out, ports.ChannelSecretRow{ChannelID: ch.ID, KeyVersion: ch.KeyVersion, EncryptedKey: ch.EncryptedKey})
	}
	return out, nil
}
func (c memChannels) BatchUpdateEncryptedKeys(ctx context.Context, rows []ports.ChannelSecretRow) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	for _, r := range rows {
		ch := c.s.channels[r.ChannelID]
		ch.KeyVersion = r.KeyVersion
		ch.EncryptedKey = r.EncryptedKey
		c.s.channels[r.ChannelID] = ch
	}
	return nil
}

type memRoutes struct{ s *memStore }

func (r memRoutes) Save(ctx context.Context, rt ports.ResponseRoute) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.routes[rt.ResponseID] = rt
	return nil
}
func (r memRoutes) Lookup(ctx context.Context, id string) (ports.ResponseRoute, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	rt, ok := r.s.routes[id]
	if !ok {
		return ports.ResponseRoute{}, shared.ErrNotFound
	}
	return rt, nil
}

type memAudit struct{ s *memStore }

func (a memAudit) Append(ctx context.Context, e ports.AuditEntry) error {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	e.ID = a.s.nextAuditID
	a.s.nextAuditID++
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	a.s.audits = append(a.s.audits, e)
	return nil
}
func (a memAudit) List(ctx context.Context, limit, offset int) ([]ports.AuditEntry, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	return a.s.audits, nil
}

type memOptions struct{ s *memStore }

func (o memOptions) GetOptions(ctx context.Context) (ports.SystemOptions, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	return o.s.opts, nil
}
func (o memOptions) SetOptions(ctx context.Context, opts ports.SystemOptions) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	o.s.opts = opts
	return nil
}

type memRedemptions struct{ s *memStore }

func (r memRedemptions) CreateBatch(ctx context.Context, items []ports.RedemptionCode) ([]ports.RedemptionCode, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := make([]ports.RedemptionCode, 0, len(items))
	for _, it := range items {
		it.ID = r.s.nextRedempID
		r.s.nextRedempID++
		it.Status = "unused"
		it.AmountYuan = it.AmountMicro.FormatYuan()
		it.CreatedAt = time.Now().UTC()
		r.s.redemptions[it.ID] = it
		out = append(out, it)
	}
	return out, nil
}
func (r memRedemptions) List(ctx context.Context, status string, limit, offset int) ([]ports.RedemptionCode, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var out []ports.RedemptionCode
	for _, rc := range r.s.redemptions {
		if status != "" && rc.Status != status {
			continue
		}
		if rc.Status == "used" && len(rc.Code) > 16 {
			rc.Code = rc.Code[:14] + "****"
		}
		out = append(out, rc)
	}
	return out, nil
}
func (r memRedemptions) Disable(ctx context.Context, id int64) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	rc, ok := r.s.redemptions[id]
	if !ok || rc.Status != "unused" {
		return shared.NewSafeError(shared.ErrConflict, "兑换码不存在或已被使用/禁用")
	}
	rc.Status = "disabled"
	r.s.redemptions[id] = rc
	return nil
}
func (r memRedemptions) Redeem(ctx context.Context, code string, customerID int64, affEnabled bool, affPermille int64) (money.MicroYuan, money.MicroYuan, int64, money.MicroYuan, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	code = strings.TrimSpace(code)
	var target *ports.RedemptionCode
	for id, rc := range r.s.redemptions {
		if rc.Code == code {
			cp := rc
			cp.ID = id
			target = &cp
			break
		}
	}
	if target == nil {
		return 0, 0, 0, 0, shared.NewSafeError(shared.ErrNotFound, "兑换码无效")
	}
	if target.Status != "unused" {
		return 0, 0, 0, 0, shared.NewSafeError(shared.ErrConflict, "兑换码已使用或已失效")
	}
	c, ok := r.s.customers[customerID]
	if !ok {
		return 0, 0, 0, 0, shared.ErrNotFound
	}
	now := time.Now().UTC()
	target.Status = "used"
	target.UsedBy = &customerID
	target.UsedAt = &now
	r.s.redemptions[target.ID] = *target

	c.Balance = c.Balance.Add(target.AmountMicro)
	if c.Status != customer.StatusFrozen && !c.Balance.Negative() {
		c.Status = customer.StatusActive
	}
	r.s.customers[customerID] = c
	r.s.ledger = append(r.s.ledger, ports.LedgerItem{
		ID: r.s.nextLedgerID, CustomerID: customerID, Kind: "redemption",
		Amount: target.AmountMicro, BalanceAfter: c.Balance, Note: "兑换码充值", CreatedAt: now,
	})
	r.s.nextLedgerID++

	var invID int64
	var affReward money.MicroYuan
	if affEnabled && c.InviterID != nil && *c.InviterID > 0 && *c.InviterID != customerID && affPermille > 0 {
		if inv, ok := r.s.customers[*c.InviterID]; ok {
			affReward = money.MicroYuan((target.AmountMicro.Int64() * affPermille) / 1000)
			if affReward > 0 {
				inv.Balance = inv.Balance.Add(affReward)
				inv.AffTotal = inv.AffTotal.Add(affReward)
				if inv.Status != customer.StatusFrozen && !inv.Balance.Negative() {
					inv.Status = customer.StatusActive
				}
				r.s.customers[inv.ID] = inv
				r.s.ledger = append(r.s.ledger, ports.LedgerItem{
					ID: r.s.nextLedgerID, CustomerID: inv.ID, Kind: "aff_reward",
					Amount: affReward, BalanceAfter: inv.Balance, OperatorID: customerID,
					Note: fmt.Sprintf("下级客户 #%d 卡密兑换返利", customerID), CreatedAt: now,
				})
				r.s.nextLedgerID++
				invID = inv.ID
			}
		}
	}
	return target.AmountMicro, c.Balance, invID, affReward, nil
}

// memAdmission mimics admission.lua / deduct.lua / release.lua exact semantics
type memAdmission struct {
	mu              sync.Mutex
	balances        map[int64]money.MicroYuan
	inflight        map[int64]int
	reserves        map[int64]map[string]money.MicroYuan
	reserveTotal    map[int64]money.MicroYuan
	tokReserves     map[int64]map[string]money.MicroYuan
	tokReserveTotal map[int64]money.MicroYuan
	syncDirty       map[int64]bool
	globalPaused    bool
	settled         map[string]bool
	tokCache        map[string]ports.TokenCacheEntry
	custVer         map[int64]int
	failDeduct      error
}

func newMemAdmission() *memAdmission {
	return &memAdmission{
		balances:        map[int64]money.MicroYuan{},
		inflight:        map[int64]int{},
		reserves:        map[int64]map[string]money.MicroYuan{},
		reserveTotal:    map[int64]money.MicroYuan{},
		tokReserves:     map[int64]map[string]money.MicroYuan{},
		tokReserveTotal: map[int64]money.MicroYuan{},
		syncDirty:       map[int64]bool{},
		settled:         map[string]bool{},
		tokCache:        map[string]ports.TokenCacheEntry{},
		custVer:         map[int64]int{},
	}
}

func (a *memAdmission) TryAdmit(ctx context.Context, reqID requestid.ID, cid, tid int64, est money.MicroYuan, concMax int, arrearsLimit int64) (ports.AdmissionResult, error) {
	return a.TryAdmitWithToken(ctx, reqID, cid, tid, est, concMax, arrearsLimit, -1)
}

func (a *memAdmission) TryAdmitWithToken(ctx context.Context, reqID requestid.ID, cid, tid int64, est money.MicroYuan, concMax int, arrearsLimit, tokenRemain int64) (ports.AdmissionResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.globalPaused || a.syncDirty[cid] {
		return ports.AdmitPaused, nil
	}
	bal, ok := a.balances[cid]
	if !ok {
		return ports.AdmitBalanceMissing, nil
	}
	if bal < 0 {
		return ports.AdmitInsufficientFunds, nil
	}
	if tokenRemain == 0 && est > 0 {
		return ports.AdmitInsufficientFunds, nil
	}
	if a.inflight[tid] >= concMax {
		return ports.AdmitConcurrencyFull, nil
	}
	if a.reserves[cid] == nil {
		a.reserves[cid] = map[string]money.MicroYuan{}
	}
	if _, dup := a.reserves[cid][reqID.String()]; dup {
		return ports.AdmitDuplicate, nil
	}
	rt := a.reserveTotal[cid]
	if rt > 0 && (bal-(rt+est)) < money.MicroYuan(-arrearsLimit) {
		return ports.AdmitArrearsProjected, nil
	}
	if tokenRemain >= 0 {
		trt := a.tokReserveTotal[tid]
		if trt > 0 && (trt+est) > money.MicroYuan(tokenRemain) {
			return ports.AdmitArrearsProjected, nil
		}
		if a.tokReserves[tid] == nil {
			a.tokReserves[tid] = map[string]money.MicroYuan{}
		}
		a.tokReserves[tid][reqID.String()] = est
		a.tokReserveTotal[tid] = trt + est
	}
	a.inflight[tid]++
	a.reserves[cid][reqID.String()] = est
	a.reserveTotal[cid] = rt + est
	return ports.AdmitOK, nil
}

func (a *memAdmission) Release(ctx context.Context, reqID requestid.ID, cid, tid int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ter, tok := a.tokReserves[tid][reqID.String()]; tok {
		delete(a.tokReserves[tid], reqID.String())
		if a.tokReserveTotal[tid] >= ter {
			a.tokReserveTotal[tid] -= ter
		} else {
			a.tokReserveTotal[tid] = 0
		}
	}
	est, ok := a.reserves[cid][reqID.String()]
	if !ok {
		return nil
	}
	delete(a.reserves[cid], reqID.String())
	if a.reserveTotal[cid] >= est {
		a.reserveTotal[cid] -= est
	} else {
		a.reserveTotal[cid] = 0
	}
	if a.inflight[tid] > 0 {
		a.inflight[tid]--
	}
	return nil
}

func (a *memAdmission) Deduct(ctx context.Context, reqID requestid.ID, cid, tid int64, cost money.MicroYuan) (bool, money.MicroYuan, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failDeduct != nil {
		err := a.failDeduct
		a.failDeduct = nil
		return false, 0, err
	}
	if a.settled[reqID.String()] {
		return false, a.balances[cid], nil
	}
	if ter, tok := a.tokReserves[tid][reqID.String()]; tok {
		delete(a.tokReserves[tid], reqID.String())
		if a.tokReserveTotal[tid] >= ter {
			a.tokReserveTotal[tid] -= ter
		} else {
			a.tokReserveTotal[tid] = 0
		}
	}
	if est, ok := a.reserves[cid][reqID.String()]; ok {
		delete(a.reserves[cid], reqID.String())
		a.reserveTotal[cid] -= est
		if a.reserveTotal[cid] < 0 {
			a.reserveTotal[cid] = 0
		}
		if a.inflight[tid] > 0 {
			a.inflight[tid]--
		}
	}
	a.balances[cid] -= cost
	a.settled[reqID.String()] = true
	return true, a.balances[cid], nil
}

func (a *memAdmission) Credit(ctx context.Context, cid int64, amt money.MicroYuan) (money.MicroYuan, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.balances[cid] += amt
	return a.balances[cid], nil
}
func (a *memAdmission) SetBalance(ctx context.Context, cid int64, bal money.MicroYuan) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.balances[cid] = bal
	return nil
}
func (a *memAdmission) Balance(ctx context.Context, cid int64) (money.MicroYuan, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, ok := a.balances[cid]
	if !ok {
		return 0, errors.New("missing")
	}
	return b, nil
}
func (a *memAdmission) ReservedTotal(ctx context.Context, cid int64) (money.MicroYuan, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reserveTotal[cid], nil
}
func (a *memAdmission) ClearStaleLeases(ctx context.Context, cid int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.reserves, cid)
	delete(a.reserveTotal, cid)
	return nil
}
func (a *memAdmission) SetSyncDirty(ctx context.Context, cid int64, dirty bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.syncDirty[cid] = dirty
	return nil
}
func (a *memAdmission) IsSyncDirty(ctx context.Context, cid int64) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.syncDirty[cid], nil
}
func (a *memAdmission) SetGlobalPaused(ctx context.Context, paused bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.globalPaused = paused
	return nil
}
func (a *memAdmission) IsGlobalPaused(ctx context.Context) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.globalPaused, nil
}
func (a *memAdmission) GetTokenCache(ctx context.Context, prefix string) (ports.TokenCacheEntry, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.tokCache[prefix]
	return e, ok, nil
}
func (a *memAdmission) SetTokenCache(ctx context.Context, prefix string, entry ports.TokenCacheEntry, ttl time.Duration) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokCache[prefix] = entry
	return nil
}
func (a *memAdmission) InvalidateToken(ctx context.Context, prefix string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.tokCache, prefix)
	return nil
}
func (a *memAdmission) SetCustomerVersion(ctx context.Context, cid int64, ver int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.custVer[cid] = ver
	return nil
}
func (a *memAdmission) GetCustomerVersion(ctx context.Context, cid int64) (int, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.custVer[cid]
	return v, ok, nil
}
func (a *memAdmission) Ping(ctx context.Context) error { return nil }

type fakeUpstream struct {
	fn func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ev ports.UpstreamEvent, class protocol.EventClass) error) (ports.UpstreamResult, error)
}

func (f fakeUpstream) Call(ctx context.Context, req ports.UpstreamRequest, onEvent func(ev ports.UpstreamEvent, class protocol.EventClass) error) (ports.UpstreamResult, error) {
	return f.fn(ctx, req, onEvent)
}
func (f fakeUpstream) ValidateBaseURL(ctx context.Context, rawURL string) error {
	return upstream.New(nil, nil, time.Second, time.Second, false).ValidateBaseURL(ctx, rawURL)
}
func (f fakeUpstream) Probe(ctx context.Context, ch channel.Channel) error { return nil }

type testEnv struct {
	store     *memStore
	adm       *memAdmission
	kr        *crypto.Keyring
	signer    *crypto.SessionSigner
	hasher    *crypto.BcryptHasher
	admSvc    *admin.Admin
	recharger *recharge.Recharger
	settler   *settlement.Settler
	gw        *gateway.Gateway
	srv       *httpapi.Server
	handler   http.Handler
	adminCust customer.Customer
	custA     customer.Customer
	custB     customer.Customer
	grp       group.Group
	ch        channel.Channel
	tokASec   string
	tokA      token.Token
	tokBSec   string
	tokB      token.Token
}

func newTestEnv(t *testing.T, up ports.Upstream, webDir string) *testEnv {
	t.Helper()
	ctx := context.Background()
	store := newMemStore()
	adm := newMemAdmission()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	kr, err := crypto.NewKeyringFromBytes(key)
	if err != nil {
		t.Fatal(err)
	}
	signer := crypto.NewSessionSigner(kr.DeriveSessionSecret())
	hasher := &crypto.BcryptHasher{Cost: 4} // fast test cost
	metrics := observability.NewMetrics()
	idGen := crypto.NewIDGenerator()
	q, err := queue.NewFileQueue(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if up == nil {
		up = fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
			return ports.UpstreamResult{
				StatusCode:   200,
				Body:         []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":20}}`),
				Usage:        billing.Usage{InputTokens: 10, OutputTokens: 20},
				HasUsage:     true,
				FirstByteHit: true,
			}, nil
		}}
	}

	settler := &settlement.Settler{Ledger: store, Customers: store, Admission: adm, Queue: q, Metrics: metrics, MaxPending: 100}
	recharger := &recharge.Recharger{Ledger: store, Customers: store, Admission: adm, Audit: memAudit{store}, Options: memOptions{store}}
	admSvc := &admin.Admin{
		Customers: store, Tokens: memTokens{store}, Groups: memGroups{store}, Channels: memChannels{store},
		Audit: memAudit{store}, Options: memOptions{store}, Redemptions: memRedemptions{store},
		Admission: adm, Upstream: up, Cipher: kr, Hasher: hasher, GiftMicro: money.SignupGift,
	}
	gw := &gateway.Gateway{
		Customers: store, Tokens: memTokens{store}, Groups: memGroups{store}, Channels: memChannels{store},
		ResponseRoutes: memRoutes{store}, Ledger: store, Admission: adm, Upstream: up, Settler: settler,
		Converter: protocol.NewConverter(), IDGen: idGen, Metrics: metrics, DefaultMaxTokens: 4096,
		DisconnectBytesPTok: 2, CircuitThreshold: 3, CircuitCooldown: 30 * time.Second,
	}

	// Seed admin, custA, custB, group, channel, tokens
	pwHash, _ := hasher.Hash("secret123")
	adminCust, _ := store.Create(ctx, customer.Customer{Name: "admin", PasswordHash: pwHash, Role: customer.RoleAdmin, Status: customer.StatusActive, TokenVersion: 1}, money.SignupGift)
	adminActor := admin.Actor{CustomerID: adminCust.ID, Role: customer.RoleAdmin}

	grp, _ := admSvc.CreateGroup(ctx, adminActor, group.Group{Name: "default", IsPublic: true, PriceRatioPermille: 1000, ConcurrencyMax: 5, ArrearsLimitMicro: 0, DefaultMaxTokens: 4096})
	_ = admSvc.ReplaceGroupModels(ctx, adminActor, grp.ID, []group.ModelRate{
		{ModelID: "claude-test", InputMicroPerMillion: 3_000_000, OutputMicroPerMillion: 15_000_000},
		{ModelID: "gpt-test", InputMicroPerMillion: 2_000_000, OutputMicroPerMillion: 8_000_000},
	})
	ver, enc, _ := kr.Encrypt([]byte("sk-upstream-secret"))
	ch, _ := (memChannels{store}).Create(ctx, channel.Channel{
		Name: "ch-main", Protocol: channel.ProtocolAnthropic, BaseURL: "https://api.example.com",
		Models: []string{"claude-test"}, SupportsUsage: true, Healthy: true, Priority: 1, KeyVersion: ver, EncryptedKey: enc,
	})
	_ = admSvc.ReplaceGroupChannels(ctx, adminActor, grp.ID, []int64{ch.ID})
	grp, _ = (memGroups{store}).GetByID(ctx, grp.ID)

	custA, _ := admSvc.CreateCustomer(ctx, adminActor, admin.CreateCustomerInput{Name: "alice", Password: "passwordA", Role: customer.RoleCustomer, GroupID: grp.ID})
	custB, _ := admSvc.CreateCustomer(ctx, adminActor, admin.CreateCustomerInput{Name: "bob", Password: "passwordB", Role: customer.RoleCustomer, GroupID: grp.ID})

	tokA, tokASec, _ := admSvc.CreateToken(ctx, custA.ID, "alice-key", []int64{grp.ID}, 0, -1, adminActor)
	tokB, tokBSec, _ := admSvc.CreateToken(ctx, custB.ID, "bob-key", []int64{grp.ID}, 0, -1, adminActor)

	trusted, _ := config.ParseAndValidateTrustedProxies([]string{"127.0.0.1/32"})
	cons := &console.Handler{
		Customers: store, Tokens: memTokens{store}, Groups: memGroups{store}, Channels: memChannels{store},
		Ledger: store, Audit: memAudit{store}, Options: memOptions{store}, Redemptions: memRedemptions{store},
		Admission: adm, Queue: q, Admin: admSvc, Recharger: recharger,
		Hasher: hasher, Signer: signer, Metrics: metrics, SessionTTL: time.Hour,
		ReqIDFn: func(r *http.Request) requestid.ID { return httpapi.RequestIDFromContext(r.Context()) },
	}
	srv := &httpapi.Server{Gateway: gw, Console: cons, IDGen: idGen, TrustedProxies: trusted, WebDir: webDir}
	cons.ClientIPFn = srv.ClientIP
	h, err := srv.Handler()
	if err != nil {
		t.Fatal(err)
	}

	return &testEnv{
		store: store, adm: adm, kr: kr, signer: signer, hasher: hasher,
		admSvc: admSvc, recharger: recharger, settler: settler, gw: gw, srv: srv, handler: h,
		adminCust: adminCust, custA: custA, custB: custB, grp: grp, ch: ch,
		tokA: tokA, tokASec: tokASec, tokB: tokB, tokBSec: tokBSec,
	}
}

func (e *testEnv) sessionCookie(c customer.Customer) *http.Cookie {
	tok, _ := e.signer.Sign(ports.SessionClaims{
		CustomerID: c.ID, Role: c.Role, TokenVersion: c.TokenVersion, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	return &http.Cookie{Name: console.SessionCookieName, Value: tok}
}

// ---------------------------------------------------------------------------
// 22 Contract & Vulnerability Checklist Tests (zero Skips!)
// ---------------------------------------------------------------------------

func TestUnauthenticatedAccessRejected(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/anthropic/v1/messages"},
		{http.MethodPost, "/openai/v1/chat/completions"},
		{http.MethodPost, "/openai/v1/responses"},
		{http.MethodGet, "/console/balance"},
		{http.MethodGet, "/console/bills"},
		{http.MethodGet, "/admin/v1/customers"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: expected 401, got %d (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if !requestid.ID(rec.Header().Get("x-request-id")).Valid() {
			t.Fatalf("%s %s: missing valid x-request-id", tc.method, tc.path)
		}
	}
}

func TestCrossCustomerAccessRejected(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	// Revoking customer B's token as customer A must return 404 (no existence leak)
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/console/tokens/%d/revoke", env.tokB.ID), nil)
	req.AddCookie(env.sessionCookie(env.custA))
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-customer revoke, got %d", rec.Code)
	}
	// Balance ignores forged customer_id query param
	req2 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/console/balance?customer_id=%d", env.custB.ID), nil)
	req2.AddCookie(env.sessionCookie(env.custA))
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)
	var body struct{ CustomerID int64 `json:"customer_id"` }
	_ = json.Unmarshal(rec2.Body.Bytes(), &body)
	if body.CustomerID != env.custA.ID {
		t.Fatalf("expected customer_id=%d, got %d", env.custA.ID, body.CustomerID)
	}
}

func TestCustomerCannotCallAdminAPI(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/admin/v1/customers"},
		{http.MethodPost, "/admin/v1/customers"},
		{http.MethodGet, "/admin/v1/channels"},
		{http.MethodPost, "/admin/v1/master-key/rotate"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		req.AddCookie(env.sessionCookie(env.custA))
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s: expected 403 for customer, got %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestSettlementIdempotent(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	ctx := context.Background()
	reqID, _ := requestid.Generate()
	in := settlement.Input{RequestID: reqID, CustomerID: env.custA.ID, TokenID: env.tokA.ID, CostMicro: 25_000}

	res1, err := env.settler.Settle(ctx, in)
	if err != nil || res1.Duplicate {
		t.Fatalf("first settle failed: %v dup=%v", err, res1.Duplicate)
	}
	res2, err := env.settler.Settle(ctx, in)
	if err != nil || !res2.Duplicate {
		t.Fatalf("second settle should be duplicate: %v dup=%v", err, res2.Duplicate)
	}
	c, _ := env.store.GetByID(ctx, env.custA.ID)
	want := money.SignupGift - 25_000
	if c.Balance != want {
		t.Fatalf("PG balance expected %d, got %d", want, c.Balance)
	}
	rb, _ := env.adm.Balance(ctx, env.custA.ID)
	if rb != want {
		t.Fatalf("Redis balance expected %d, got %d", want, rb)
	}
}

func TestInsufficientBalanceEnvelope(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	_ = env.adm.SetBalance(context.Background(), env.custA.ID, -100)

	// Anthropic 402 envelope
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", env.tokASec)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("anthropic expected 402, got %d: %s", rec.Code, rec.Body.String())
	}
	var anth struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &anth)
	if anth.Type != "error" || anth.Error.Type != "permission_error" {
		t.Fatalf("unexpected anthropic envelope: %s", rec.Body.String())
	}

	// OpenAI 402 envelope
	req2 := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Authorization", "Bearer "+env.tokASec)
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPaymentRequired {
		t.Fatalf("openai expected 402, got %d: %s", rec2.Code, rec2.Body.String())
	}
	var oai struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &oai)
	if oai.Error.Type != "insufficient_quota" || oai.Error.Code != "insufficient_balance" {
		t.Fatalf("unexpected openai envelope: %s", rec2.Body.String())
	}
}

func TestStaticRouteDoesNotSwallowAPI(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>ok</html>"), 0644)
	env := newTestEnv(t, nil, dir)

	for _, path := range []string{"/anthropic/v1/nope", "/openai/v1/nope", "/console/nope", "/admin/v1/nope"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: expected 404, got %d", path, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("%s: expected JSON 404, got %q", path, rec.Header().Get("Content-Type"))
		}
	}
}

func TestRevokedKeyRejectedImmediately(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	// Warm Redis token cache
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", env.tokASec)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("warm call expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// Revoke token -> zero window!
	actor := admin.Actor{CustomerID: env.custA.ID, Role: customer.RoleCustomer}
	if err := env.admSvc.RevokeToken(context.Background(), actor, env.tokA.ID); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("x-api-key", env.tokASec)
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key expected 401 immediately, got %d", rec2.Code)
	}

	// Freeze customer B -> zero window!
	if err := env.admSvc.SetCustomerStatus(context.Background(), admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}, env.custB.ID, customer.StatusFrozen); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req3.Header.Set("x-api-key", env.tokBSec)
	rec3 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("frozen customer key expected 403 immediately, got %d", rec3.Code)
	}
}

func TestForgedXForwardedForIgnored(t *testing.T) {
	// C3: untrusted remote IP forging XFF must record real peer IP
	env := newTestEnv(t, nil, t.TempDir())
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.RemoteAddr = "203.0.113.55:44321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("x-api-key", env.tokASec)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	bills, _ := env.store.ListBills(context.Background(), env.custA.ID, "", 10, 0)
	if len(bills) == 0 || bills[0].ClientIP != "203.0.113.55" {
		t.Fatalf("expected real peer IP 203.0.113.55, got %+v", bills)
	}
	// Config must reject 0.0.0.0/0
	if _, err := config.ParseAndValidateTrustedProxies([]string{"0.0.0.0/0"}); err == nil {
		t.Fatal("expected config to reject 0.0.0.0/0")
	}
}

func TestCrossCustomerBillAccessRejected(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	ctx := context.Background()
	_ = env.store.InsertCallRecord(ctx, ports.CallRecord{RequestID: "aaaa-bbbb-cccc-dddd", CustomerID: env.custA.ID, TokenID: env.tokA.ID, Protocol: protocol.KindAnthropicMessages, Model: "claude-test", Status: "ok"})

	req := httptest.NewRequest(http.MethodGet, "/console/bills/aaaa-bbbb-cccc-dddd", nil)
	req.AddCookie(env.sessionCookie(env.custB))
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-customer bill detail, got %d", rec.Code)
	}
}

func TestCrossCustomerPreviousResponseIDRejected(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	ctx := context.Background()
	// Add OpenAI channel supporting gpt-test
	ver, enc, _ := env.kr.Encrypt([]byte("sk-oai"))
	oaiCh, _ := (memChannels{env.store}).Create(ctx, channel.Channel{
		Name: "ch-oai", Protocol: channel.ProtocolOpenAI, BaseURL: "https://api.openai.example.com",
		Models: []string{"gpt-test"}, SupportsUsage: true, Healthy: true, Priority: 1, KeyVersion: ver, EncryptedKey: enc,
	})
	_ = env.admSvc.ReplaceGroupChannels(ctx, admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}, env.grp.ID, []int64{env.ch.ID, oaiCh.ID})
	// Save a response owned by customer A
	_ = (memRoutes{env.store}).Save(ctx, ports.ResponseRoute{ResponseID: "resp_owner_a", CustomerID: env.custA.ID, GroupID: env.grp.ID, ChannelID: oaiCh.ID})

	// Customer B attempts to hijack resp_owner_a -> must be 404
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"gpt-test","previous_response_id":"resp_owner_a","input":"steal"}`))
	req.Header.Set("Authorization", "Bearer "+env.tokBSec)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-customer previous_response_id, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUpstreamErrorBodySanitized(t *testing.T) {
	secretLeak := "https://secret-internal-relay.corp/v1?key=sk-upstream-LEAK999"
	fake := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		return ports.UpstreamResult{}, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试")
	}}
	env := newTestEnv(t, fake, t.TempDir())
	// Also test real upstream.Client sanitizes error body from httptest server
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"` + secretLeak + `"}}`))
	}))
	defer upSrv.Close()
	realUp := upstream.New(env.kr, nil, 2*time.Second, 2*time.Second, true)
	ch := env.ch
	ch.BaseURL = upSrv.URL
	_, err := realUp.Call(context.Background(), ports.UpstreamRequest{Channel: ch, TargetProtocol: protocol.KindAnthropicMessages, Payload: []byte(`{}`)}, nil)
	if err == nil || strings.Contains(err.Error(), "secret-internal-relay") || strings.Contains(err.Error(), "LEAK999") {
		t.Fatalf("upstream error leaked sensitive details: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", env.tokASec)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "LEAK999") {
		t.Fatalf("expected sanitized 502, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestConcurrentEstimateCannotBreachArrearsLimit(t *testing.T) {
	ctx := context.Background()
	adm := newMemAdmission()
	_ = adm.SetBalance(ctx, 1, 100_000) // 0.10 yuan
	rate := billing.Rate{InputMicroPerMillion: 3_000_000, OutputMicroPerMillion: 15_000_000}

	// Missing max_tokens must use group default (4096), NOT tiny minimum
	estNoMax := billing.Estimate(billing.EstimateInput{InputBytes: 2000, ImageCount: 2, MaxTokens: 0}, rate, 1000, 4096)
	estTiny := billing.Estimate(billing.EstimateInput{InputBytes: 100, ImageCount: 0, MaxTokens: 10}, rate, 1000, 4096)
	if estNoMax <= estTiny*10 {
		t.Fatalf("expected conservative estimate for missing max_tokens+images, got noMax=%d tiny=%d", estNoMax, estTiny)
	}

	r1, _ := requestid.Generate()
	res1, _ := adm.TryAdmit(ctx, r1, 1, 1, estNoMax, 10, 0)
	if res1 != ports.AdmitOK {
		t.Fatalf("first request should be admitted when balance>=0, got %v", res1)
	}
	// Second concurrent request must be rejected because projected balance < -arrearsLimit
	r2, _ := requestid.Generate()
	res2, _ := adm.TryAdmit(ctx, r2, 1, 1, estNoMax, 10, 0)
	if res2 != ports.AdmitArrearsProjected {
		t.Fatalf("second concurrent request should be blocked by A1, got %v", res2)
	}
}

func TestPGSuccessRedisFailureClosesAdmissionWindow(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	ctx := context.Background()
	env.adm.failDeduct = errors.New("redis connection reset")
	reqID, _ := requestid.Generate()
	res, err := env.settler.Settle(ctx, settlement.Input{RequestID: reqID, CustomerID: env.custA.ID, TokenID: env.tokA.ID, CostMicro: 10_000})
	if err == nil || !res.SyncDirty {
		t.Fatalf("expected redis failure to set SyncDirty=true, err=%v res=%+v", err, res)
	}
	// Subsequent admission MUST be fail-closed (paused)
	nextID, _ := requestid.Generate()
	admRes, _ := env.adm.TryAdmit(ctx, nextID, env.custA.ID, env.tokA.ID, 1000, 5, 0)
	if admRes != ports.AdmitPaused {
		t.Fatalf("expected admission paused after Redis deduct failure, got %v", admRes)
	}
}

func TestFirstByteExcludesControlFrames(t *testing.T) {
	// Anthropic control frames MUST NOT count as first byte
	for _, ev := range []struct{ name, data string }{
		{"ping", `{"type":"ping"}`},
		{"message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5}}}`},
		{"content_block_start", `{"type":"content_block_start","content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":""}}`},
	} {
		cls, _ := protocol.ClassifySSEEvent(protocol.KindAnthropicMessages, ev.name, []byte(ev.data))
		if cls.CountsAsFirstByte() {
			t.Fatalf("control frame %s must NOT count as first byte", ev.name)
		}
	}
	// Text delta & tool input_json_delta MUST count as first byte
	clsText, _ := protocol.ClassifySSEEvent(protocol.KindAnthropicMessages, "content_block_delta", []byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`))
	if !clsText.CountsAsFirstByte() {
		t.Fatal("text_delta must count as first byte")
	}
	clsTool, _ := protocol.ClassifySSEEvent(protocol.KindAnthropicMessages, "content_block_delta", []byte(`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`))
	if !clsTool.CountsAsFirstByte() {
		t.Fatal("input_json_delta must count as first byte")
	}
}

func TestWebSymlinkTraversalRejected(t *testing.T) {
	webDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("TOP_SECRET"), 0600)
	_ = os.WriteFile(filepath.Join(webDir, "index.html"), []byte("hello"), 0644)
	if err := os.Symlink(outside, filepath.Join(webDir, "leak.txt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env := newTestEnv(t, nil, webDir)

	req := httptest.NewRequest(http.MethodGet, "/leak.txt", nil)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "TOP_SECRET") {
		t.Fatalf("symlink escape must return 404, got %d: %s", rec.Code, rec.Body.String())
	}
	// Directory listing must also be rejected
	_ = os.Mkdir(filepath.Join(webDir, "subdir"), 0755)
	req2 := httptest.NewRequest(http.MethodGet, "/subdir/", nil)
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("directory listing must return 404, got %d", rec2.Code)
	}
}

func TestUpstreamBaseURLSSRFRejected(t *testing.T) {
	up := upstream.New(nil, nil, time.Second, time.Second, false)
	for _, bad := range []string{
		"http://example.com",
		"https://127.0.0.1:5432",
		"https://10.0.0.1",
		"https://192.168.1.1",
		"https://169.254.169.254/latest/meta-data",
		"https://user:pass@example.com",
	} {
		if err := up.ValidateBaseURL(context.Background(), bad); err == nil {
			t.Fatalf("expected SSRF rejection for %s", bad)
		}
	}
}

func TestPendingSettlementQueueSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	q1, err := queue.NewFileQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	reqID, _ := requestid.Generate()
	if err := q1.Enqueue(ports.PendingSettlement{RequestID: reqID, CustomerID: 1, TokenID: 1, CostMicro: 42_000, EnqueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	_ = q1.Close()

	// Simulate restart by reopening from disk
	q2, err := queue.NewFileQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	items, err := q2.Peek()
	if err != nil || len(items) != 1 || items[0].RequestID != reqID || items[0].CostMicro != 42_000 {
		t.Fatalf("queue lost entry after restart: err=%v items=%+v", err, items)
	}
}

func TestDisconnectEstimateUsesConservativeCoefficient(t *testing.T) {
	rate := billing.Rate{InputMicroPerMillion: 3_000_000, OutputMicroPerMillion: 15_000_000}
	u, cost := billing.DisconnectEstimate(100, 0, 100, rate, 1000, 0) // default 2 bytes/token -> 50 in + 50 out
	if u.InputTokens != 50 || u.OutputTokens != 50 {
		t.Fatalf("expected conservative 50/50 tokens, got %+v", u)
	}
	if cost != 900 { // ceil((50*3e6 + 50*15e6)*1000/1e9) = 900
		t.Fatalf("expected cost 900 micro, got %d", cost)
	}
}

func TestMasterKeyRotationDualDecrypt(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	ctx := context.Background()
	actor := admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}

	// Wrong admin password rejected
	if _, _, err := env.admSvc.RotateMasterKey(ctx, actor, "wrong"); err == nil {
		t.Fatal("expected rotation rejection on wrong admin password")
	}
	oldVer := env.kr.ActiveVersion()
	newVer, count, err := env.admSvc.RotateMasterKey(ctx, actor, "secret123")
	if err != nil || newVer != oldVer+1 || count != 1 {
		t.Fatalf("rotate failed: ver=%d count=%d err=%v", newVer, count, err)
	}
	ch, _ := (memChannels{env.store}).GetByID(ctx, env.ch.ID)
	plain, err := env.kr.Decrypt(ch.KeyVersion, ch.EncryptedKey)
	if err != nil || string(plain) != "sk-upstream-secret" {
		t.Fatalf("re-encrypted key decrypt failed: err=%v plain=%q", err, string(plain))
	}
}

func TestMonthlyPartitionPrecreated(t *testing.T) {
	store := newMemStore()
	fixedNow := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	task := &worker.PartitionTask{Ledger: store, Now: func() time.Time { return fixedNow }}
	if err := task.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"call_records_2026_12", "call_records_2027_01", "call_records_2027_02"}
	for _, w := range want {
		found := false
		for _, got := range store.monthsCreated {
			if got == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing precreated partition %s (got %v)", w, store.monthsCreated)
		}
	}
}

func TestStreamIdleTimeoutSeparateFromConnect(t *testing.T) {
	// Stream emits chunk 1 immediately, sleeps longer than connectTimeout (80ms), then emits chunk 2 (< idleTimeout 400ms).
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"))
		fl.Flush()
		time.Sleep(130 * time.Millisecond)
		_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n"))
		fl.Flush()
	}))
	defer sseSrv.Close()

	key := bytes.Repeat([]byte{0x42}, 32)
	kr, _ := crypto.NewKeyringFromBytes(key)
	ver, enc, _ := kr.Encrypt([]byte("k"))
	up := upstream.New(kr, nil, 80*time.Millisecond, 400*time.Millisecond, true)
	res, err := up.Call(context.Background(), ports.UpstreamRequest{
		Channel:        channel.Channel{ID: 1, Protocol: channel.ProtocolAnthropic, BaseURL: sseSrv.URL, KeyVersion: ver, EncryptedKey: enc},
		TargetProtocol: protocol.KindAnthropicMessages,
		Payload:        []byte(`{"stream":true}`),
		Stream:         true,
	}, nil)
	if err != nil || !res.FirstByteHit || !res.HasUsage || res.Usage.OutputTokens != 5 {
		t.Fatalf("long stream should survive past connect timeout: err=%v res=%+v", err, res)
	}
}

func TestUpstream429DoesNotTripCircuitBreaker(t *testing.T) {
	rateLimited := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		return ports.UpstreamResult{}, shared.NewSafeError(shared.ErrUpstreamRateLimited, "服务繁忙，请稍后重试")
	}}
	env := newTestEnv(t, rateLimited, t.TempDir())
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", env.tokASec)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != 529 {
			t.Fatalf("expected 529 for anthropic rate limit, got %d", rec.Code)
		}
	}
	ch, _ := (memChannels{env.store}).GetByID(context.Background(), env.ch.ID)
	if !ch.Healthy || ch.ConsecutiveFailures != 0 {
		t.Fatalf("429 must NOT trip circuit breaker: healthy=%v fails=%d", ch.Healthy, ch.ConsecutiveFailures)
	}
}

func TestDisconnectedAfterFirstByteStillSettles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fake := fakeUpstream{fn: func(c context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		cancel() // simulate client disconnecting mid-stream after receiving output
		return ports.UpstreamResult{
			StatusCode:   200,
			FirstByteHit: true,
			OutputBytes:  200,
			HasUsage:     false,
			Disconnected: true,
		}, shared.NewSafeError(shared.ErrUpstream, "客户端已断开连接")
	}}
	env := newTestEnv(t, fake, t.TempDir())
	before, _ := env.adm.Balance(context.Background(), env.custA.ID)

	_, err := env.gw.Handle(ctx, gateway.HandleRequest{
		APIKey:  env.tokASec,
		Kind:    protocol.KindAnthropicMessages,
		Payload: []byte(`{"model":"claude-test","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	})
	if err == nil {
		t.Fatal("expected disconnect error")
	}
	after, _ := env.adm.Balance(context.Background(), env.custA.ID)
	if after >= before {
		t.Fatalf("delivered content before disconnect MUST still charge: before=%d after=%d", before, after)
	}
	bills, _ := env.store.ListBills(context.Background(), env.custA.ID, "", 10, 0)
	if len(bills) == 0 || !bills[0].IsEstimated || bills[0].Status != "disconnected" {
		t.Fatalf("expected disconnected estimated bill, got %+v", bills)
	}
}

func TestRouteMissingAuthRejected(t *testing.T) {
	err := httpapi.ValidateRoutes([]httpapi.Route{
		{Method: http.MethodGet, Path: "/oops", Auth: "", Handler: func(w http.ResponseWriter, r *http.Request) {}},
	})
	if err == nil {
		t.Fatal("expected ValidateRoutes to reject route without explicit auth declaration")
	}
}

func TestExampleConfigValid(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("config.example.yaml failed validation: %v", err)
	}
	if cfg.Billing.SignupGiftMicro != 100000 || len(cfg.TrustedProxyPrefixes) == 0 {
		t.Fatalf("unexpected example config parsed values: %+v", cfg)
	}
}

func TestCustomerCannotBindUnassignedGroupOrSeeOtherGroups(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	ctx := context.Background()
	adminActor := admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}

	// Create a VIP low-price group NOT assigned to custA
	vip, err := env.admSvc.CreateGroup(ctx, adminActor, group.Group{Name: "vip-10pct", PriceRatioPermille: 100, ConcurrencyMax: 50, DefaultMaxTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}

	// 1. GET /console/groups MUST NOT return vip-10pct to custA
	req := httptest.NewRequest(http.MethodGet, "/console/groups", nil)
	req.AddCookie(env.sessionCookie(env.custA))
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "vip-10pct") {
		t.Fatalf("unassigned group leaked in /console/groups: %d %s", rec.Code, rec.Body.String())
	}

	// 2. POST /console/tokens binding vip.ID as custA MUST be rejected 403
	req2 := httptest.NewRequest(http.MethodPost, "/console/tokens", strings.NewReader(fmt.Sprintf(`{"name":"cheat","group_ids":[%d]}`, vip.ID)))
	req2.AddCookie(env.sessionCookie(env.custA))
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when binding unassigned group, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// 3. Batch-assign custA into vip group -> then removing custA immediately revokes access even for existing tokens!
	if _, err := env.admSvc.BatchAssignGroup(ctx, adminActor, []int64{env.custA.ID}, vip.ID, "add"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.admSvc.BatchAssignGroup(ctx, adminActor, []int64{env.custA.ID}, env.grp.ID, "remove"); err != nil {
		t.Fatal(err)
	}
	// custA's existing tokA only bound env.grp.ID -> must now be rejected 403 immediately
	req3 := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req3.Header.Set("x-api-key", env.tokASec)
	rec3 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("expected 403 immediately after removing group from customer, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestCrossProtocolStreamingTranslatedEndToEnd(t *testing.T) {
	// OpenAI Chat client calling /openai/v1/chat/completions (stream:true) backed by Anthropic upstream SSE channel!
	fake := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		if req.TargetProtocol != protocol.KindAnthropicMessages {
			return ports.UpstreamResult{}, fmt.Errorf("expected anthropic upstream, got %s", req.TargetProtocol)
		}
		events := []struct {
			name string
			data string
			cls  protocol.EventClass
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_s1","model":"claude-test","usage":{"input_tokens":4}}}`, protocol.EventControl},
			{"content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"世界"}}`, protocol.EventContentDelta},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`, protocol.EventUsage},
			{"message_stop", `{"type":"message_stop"}`, protocol.EventDone},
		}
		for _, ev := range events {
			raw := []byte("event: " + ev.name + "\ndata: " + ev.data + "\n\n")
			if err := onEvent(ports.UpstreamEvent{EventName: ev.name, Data: []byte(ev.data), Raw: raw}, ev.cls); err != nil {
				return ports.UpstreamResult{}, err
			}
		}
		return ports.UpstreamResult{
			StatusCode: 200, FirstByteHit: true, HasUsage: true,
			Usage: billing.Usage{InputTokens: 4, OutputTokens: 2}, OutputBytes: 6,
		}, nil
	}}
	env := newTestEnv(t, fake, t.TempDir())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(`{"model":"claude-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+env.tokASec)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"chat.completion.chunk"`) || !strings.Contains(body, `"世界"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("expected translated OpenAI SSE chunks, got: %s", body)
	}
	if strings.Contains(body, "content_block_delta") {
		t.Fatalf("raw Anthropic SSE leaked to OpenAI client: %s", body)
	}
}

func TestLoginBruteForceAndCSRFAndDotfiles(t *testing.T) {
	webDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(webDir, "index.html"), []byte("ok"), 0644)
	_ = os.WriteFile(filepath.Join(webDir, ".env"), []byte("SECRET=leak"), 0600)
	env := newTestEnv(t, nil, webDir)

	// 1. Dotfile blocked in web/
	rDot := httptest.NewRequest(http.MethodGet, "/.env", nil)
	wDot := httptest.NewRecorder()
	env.handler.ServeHTTP(wDot, rDot)
	if wDot.Code != http.StatusNotFound || strings.Contains(wDot.Body.String(), "SECRET") {
		t.Fatalf(".env must return 404, got %d", wDot.Code)
	}

	// 2. Cross-origin CSRF on mutation rejected
	rCSRF := httptest.NewRequest(http.MethodPost, "/console/tokens", strings.NewReader(`{"name":"x","group_ids":[1]}`))
	rCSRF.Host = "relay.example.com"
	rCSRF.Header.Set("Origin", "https://evil.attacker.com")
	rCSRF.AddCookie(env.sessionCookie(env.custA))
	wCSRF := httptest.NewRecorder()
	env.handler.ServeHTTP(wCSRF, rCSRF)
	if wCSRF.Code != http.StatusForbidden {
		t.Fatalf("cross-origin mutation must return 403, got %d", wCSRF.Code)
	}

	// 3. Login brute-force rate limit triggers 429
	for i := 0; i < 9; i++ {
		rLog := httptest.NewRequest(http.MethodPost, "/console/login", strings.NewReader(`{"name":"alice","password":"wrong"}`))
		rLog.RemoteAddr = "198.51.100.10:1234"
		wLog := httptest.NewRecorder()
		env.handler.ServeHTTP(wLog, rLog)
		if i < 8 && wLog.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i, wLog.Code)
		}
		if i >= 8 && wLog.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt %d expected 429 rate limit, got %d", i, wLog.Code)
		}
	}
}

func TestUpstreamRedirectBlockedAndMultiHeaderXFF(t *testing.T) {
	// 1. Redirect SSRF blocked (must NOT follow 302 to internal target)
	redirectHit := false
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHit = true
		w.WriteHeader(200)
	}))
	defer internalTarget.Close()
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalTarget.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	key := bytes.Repeat([]byte{0x11}, 32)
	kr, _ := crypto.NewKeyringFromBytes(key)
	ver, enc, _ := kr.Encrypt([]byte("sk-secret-key"))
	up := upstream.New(kr, nil, time.Second, time.Second, true)
	_, err := up.Call(context.Background(), ports.UpstreamRequest{
		Channel:        channel.Channel{ID: 1, Protocol: channel.ProtocolOpenAI, BaseURL: redirSrv.URL, KeyVersion: ver, EncryptedKey: enc},
		TargetProtocol: protocol.KindOpenAIChat,
		Payload:        []byte(`{}`),
	}, nil)
	if err == nil || redirectHit {
		t.Fatalf("upstream MUST NOT follow redirects: err=%v redirectHit=%v", err, redirectHit)
	}

	// 2. Multi-header X-Forwarded-For spoofing defense
	trusted, _ := config.ParseAndValidateTrustedProxies([]string{"127.0.0.1/32"})
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", nil)
	req.RemoteAddr = "127.0.0.1:4567"
	req.Header.Add("X-Forwarded-For", "1.1.1.1")        // client-spoofed first header
	req.Header.Add("X-Forwarded-For", "203.0.113.88")   // real proxy-appended second header
	if got := httpapi.ExtractClientIP(req, trusted); got != "203.0.113.88" {
		t.Fatalf("expected rightmost untrusted IP 203.0.113.88, got %s", got)
	}

	// 3. Master Key rotation aborts cleanly BEFORE DB touch if persist directory is read-only
	roDir := filepath.Join(t.TempDir(), "ro")
	_ = os.Mkdir(roDir, 0755)
	mkPath := filepath.Join(roDir, "master.key")
	_ = os.WriteFile(mkPath, bytes.Repeat([]byte("ab"), 32), 0400)
	_ = os.Chmod(roDir, 0555)
	defer os.Chmod(roDir, 0755)
	roKr, err := crypto.LoadKeyringFromFile(mkPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if err := roKr.VerifyWritable(); err == nil {
			t.Fatal("expected VerifyWritable to fail on read-only directory")
		}
	}
}

func TestAdminSelfFreezeRejected(t *testing.T) {
	env := newTestEnv(t, nil, t.TempDir())
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/v1/customers/%d/status", env.adminCust.ID), strings.NewReader(`{"status":"frozen"}`))
	req.AddCookie(env.sessionCookie(env.adminCust))
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("self-freeze MUST return 409 Conflict, got %d (%s)", rec.Code, rec.Body.String())
	}
	// Verify admin account remains active
	admAfter, err := env.store.GetByID(context.Background(), env.adminCust.ID)
	if err != nil || admAfter.Status != customer.StatusActive {
		t.Fatalf("admin account must stay active, got status=%s err=%v", admAfter.Status, err)
	}
}

func TestV2OpenAIStandardAndEmbeddingsEndpoints(t *testing.T) {
	ctx := context.Background()
	var seenModels []string
	var seenKinds []protocol.Kind
	up := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		seenModels = append(seenModels, req.TargetModel)
		seenKinds = append(seenKinds, req.TargetProtocol)
		if req.TargetProtocol == protocol.KindOpenAIEmbeddings {
			return ports.UpstreamResult{
				StatusCode:   200,
				Body:         []byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":12,"total_tokens":12}}`),
				Usage:        billing.Usage{InputTokens: 12, OutputTokens: 0},
				HasUsage:     true,
				FirstByteHit: true,
			}, nil
		}
		return ports.UpstreamResult{
			StatusCode:   200,
			Body:         []byte(`{"id":"chatcmpl_1","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi-oai"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":5}}`),
			Usage:        billing.Usage{InputTokens: 15, OutputTokens: 5},
			HasUsage:     true,
			FirstByteHit: true,
		}, nil
	}}
	env := newTestEnv(t, up, t.TempDir())
	admActor := admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}
	_ = env.admSvc.ReplaceGroupModels(ctx, admActor, env.grp.ID, []group.ModelRate{
		{ModelID: "claude-test", InputMicroPerMillion: 3_000_000, OutputMicroPerMillion: 15_000_000},
		{ModelID: "gpt-test", InputMicroPerMillion: 2_000_000, OutputMicroPerMillion: 8_000_000},
		{ModelID: "text-embedding-3-small", InputMicroPerMillion: 1_000_000, OutputMicroPerMillion: 0},
	})
	chOai, err := env.admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "ch-oai", Protocol: channel.ProtocolOpenAI, BaseURL: "https://api.openai.com",
		APIKey: "sk-oai-secret", Models: []string{"gpt-test", "text-embedding-3-small"}, SupportsUsage: true, Priority: 1, Weight: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = env.admSvc.ReplaceGroupChannels(ctx, admActor, env.grp.ID, []int64{env.ch.ID, chOai.ID})

	// 1. GET /v1/models lists authorized models in OpenAI format
	rMod := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rMod.Header.Set("Authorization", "Bearer "+env.tokASec)
	wMod := httptest.NewRecorder()
	env.handler.ServeHTTP(wMod, rMod)
	if wMod.Code != 200 || !strings.Contains(wMod.Body.String(), `"text-embedding-3-small"`) || !strings.Contains(wMod.Body.String(), `"gpt-test"`) {
		t.Fatalf("GET /v1/models failed: %d %s", wMod.Code, wMod.Body.String())
	}

	// 2. POST /v1/chat/completions standard alias
	rChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}]}`))
	rChat.Header.Set("Authorization", "Bearer "+env.tokASec)
	wChat := httptest.NewRecorder()
	env.handler.ServeHTTP(wChat, rChat)
	if wChat.Code != 200 || !strings.Contains(wChat.Body.String(), `"hi-oai"`) {
		t.Fatalf("POST /v1/chat/completions failed: %d %s", wChat.Code, wChat.Body.String())
	}

	// 3. POST /v1/embeddings and /openai/v1/embeddings
	for _, ep := range []string{"/v1/embeddings", "/openai/v1/embeddings"} {
		rEmb := httptest.NewRequest(http.MethodPost, ep, strings.NewReader(`{"model":"text-embedding-3-small","input":"hello"}`))
		rEmb.Header.Set("Authorization", "Bearer "+env.tokASec)
		wEmb := httptest.NewRecorder()
		env.handler.ServeHTTP(wEmb, rEmb)
		if wEmb.Code != 200 || !strings.Contains(wEmb.Body.String(), `"embedding"`) {
			t.Fatalf("POST %s failed: %d %s", ep, wEmb.Code, wEmb.Body.String())
		}
	}
	if len(seenKinds) != 3 || seenKinds[1] != protocol.KindOpenAIEmbeddings || seenKinds[2] != protocol.KindOpenAIEmbeddings {
		t.Fatalf("unexpected upstream kinds: %+v", seenKinds)
	}
}

func TestV2GeminiNativeAndCrossProtocol(t *testing.T) {
	ctx := context.Background()
	up := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		if req.TargetProtocol != protocol.KindOpenAIChat {
			return ports.UpstreamResult{}, fmt.Errorf("expected openai upstream for cross-protocol gemini, got %s", req.TargetProtocol)
		}
		if req.Stream {
			_ = onEvent(ports.UpstreamEvent{Data: []byte(`{"id":"c1","choices":[{"index":0,"delta":{"content":"GemStream"}}]}`)}, protocol.EventContentDelta)
			_ = onEvent(ports.UpstreamEvent{Data: []byte(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":4}}`)}, protocol.EventUsage)
			return ports.UpstreamResult{StatusCode: 200, Usage: billing.Usage{InputTokens: 8, OutputTokens: 4}, HasUsage: true, FirstByteHit: true}, nil
		}
		return ports.UpstreamResult{
			StatusCode:   200,
			Body:         []byte(`{"id":"c2","object":"chat.completion","model":"gpt-proxy","choices":[{"index":0,"message":{"role":"assistant","content":"GemOK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":6}}`),
			Usage:        billing.Usage{InputTokens: 10, OutputTokens: 6},
			HasUsage:     true,
			FirstByteHit: true,
		}, nil
	}}
	env := newTestEnv(t, up, t.TempDir())
	admActor := admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}
	_ = env.admSvc.ReplaceGroupModels(ctx, admActor, env.grp.ID, []group.ModelRate{
		{ModelID: "gemini-2.5-flash", InputMicroPerMillion: 1_000_000, OutputMicroPerMillion: 2_000_000},
	})
	chOai, _ := env.admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "ch-oai-gem", Protocol: channel.ProtocolOpenAI, BaseURL: "https://api.openai.com",
		APIKey: "sk-oai", Models: []string{"gemini-2.5-flash"}, SupportsUsage: true, Priority: 1, Weight: 10,
	})
	_ = env.admSvc.ReplaceGroupChannels(ctx, admActor, env.grp.ID, []int64{chOai.ID})

	// 1. Non-stream Gemini with ?key= auth
	r1 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent?key="+env.tokASec, strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	w1 := httptest.NewRecorder()
	env.handler.ServeHTTP(w1, r1)
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), `"GemOK"`) || !strings.Contains(w1.Body.String(), `"usageMetadata"`) {
		t.Fatalf("Gemini generateContent failed: %d %s", w1.Code, w1.Body.String())
	}

	// 2. Ensure ?key= is NOT accepted on OpenAI endpoints
	rQOpenAI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?key="+env.tokASec, strings.NewReader(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`))
	wQOpenAI := httptest.NewRecorder()
	env.handler.ServeHTTP(wQOpenAI, rQOpenAI)
	if wQOpenAI.Code != http.StatusUnauthorized {
		t.Fatalf("query ?key= MUST NOT authenticate OpenAI endpoints, got %d", wQOpenAI.Code)
	}

	// 3. Stream Gemini with x-goog-api-key + SSE
	r2 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"stream"}]}]}`))
	r2.Header.Set("x-goog-api-key", env.tokASec)
	w2 := httptest.NewRecorder()
	env.handler.ServeHTTP(w2, r2)
	if w2.Code != 200 || !strings.Contains(w2.Body.String(), `"GemStream"`) || !strings.Contains(w2.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Gemini streamGenerateContent failed: %d (%s) %s", w2.Code, w2.Header().Get("Content-Type"), w2.Body.String())
	}

	// 4. Gemini error envelope format
	rBad := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", strings.NewReader(`{}`))
	wBad := httptest.NewRecorder()
	env.handler.ServeHTTP(wBad, rBad)
	if wBad.Code != http.StatusUnauthorized || !strings.Contains(wBad.Body.String(), `"UNAUTHENTICATED"`) {
		t.Fatalf("expected Gemini error envelope 401 UNAUTHENTICATED, got %d %s", wBad.Code, wBad.Body.String())
	}
}

func TestV2TokenQuotasWhitelistExpiryAndToggle(t *testing.T) {
	ctx := context.Background()
	upstreamCalls := 0
	up := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		upstreamCalls++
		return ports.UpstreamResult{
			StatusCode:   200,
			Body:         []byte(`{"id":"msg_q","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1000,"output_tokens":1000}}`),
			Usage:        billing.Usage{InputTokens: 1000, OutputTokens: 1000}, // cost on claude-test: 3000 + 15000 = 18000 micro
			HasUsage:     true,
			FirstByteHit: true,
		}, nil
	}}
	env := newTestEnv(t, up, t.TempDir())
	_, _ = env.recharger.Credit(ctx, env.custA.ID, 5_000_000, "recharge", "topup", env.adminCust.ID, "127.0.0.1", "r1")

	future := time.Now().UTC().Add(2 * time.Hour)
	quota := int64(15_000)
	tokCap, secCap, err := env.admSvc.CreateTokenExtended(ctx, admin.CreateTokenInput{
		OwnerID:         env.custA.ID,
		Name:            "capped",
		GroupIDs:        []int64{env.grp.ID},
		QuotaLimitMicro: &quota,
		ExpiredAt:       &future,
		Models:          []string{"claude-test"},
		AllowIPs:        []string{"10.77.0.0/24"},
	}, admin.Actor{CustomerID: env.custA.ID, Role: customer.RoleCustomer})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Wrong IP rejected on both /v1/models and inference
	rBadIP := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rBadIP.RemoteAddr = "198.51.100.5:1234"
	rBadIP.Header.Set("Authorization", "Bearer "+secCap)
	wBadIP := httptest.NewRecorder()
	env.handler.ServeHTTP(wBadIP, rBadIP)
	if wBadIP.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed IP, got %d %s", wBadIP.Code, wBadIP.Body.String())
	}

	// 2. Allowed IP via trusted proxy XFF filters /v1/models to token whitelist
	rMod := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rMod.RemoteAddr = "127.0.0.1:1234"
	rMod.Header.Set("X-Forwarded-For", "10.77.0.42")
	rMod.Header.Set("Authorization", "Bearer "+secCap)
	wMod := httptest.NewRecorder()
	env.handler.ServeHTTP(wMod, rMod)
	if wMod.Code != 200 || !strings.Contains(wMod.Body.String(), `"claude-test"`) || strings.Contains(wMod.Body.String(), `"gpt-test"`) {
		t.Fatalf("expected only claude-test in /v1/models whitelist, got %d %s", wMod.Code, wMod.Body.String())
	}

	// 3. Disallowed model rejected (403)
	rBadMod := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}]}`))
	rBadMod.RemoteAddr = "127.0.0.1:1234"
	rBadMod.Header.Set("X-Forwarded-For", "10.77.0.42")
	rBadMod.Header.Set("Authorization", "Bearer "+secCap)
	wBadMod := httptest.NewRecorder()
	env.handler.ServeHTTP(wBadMod, rBadMod)
	if wBadMod.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-whitelisted model, got %d %s", wBadMod.Code, wBadMod.Body.String())
	}

	// 4. First call uses 18,000 >= 15,000 cap -> 2nd call hits 402 exhausted quota
	rCall1 := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	rCall1.RemoteAddr = "127.0.0.1:1234"
	rCall1.Header.Set("X-Forwarded-For", "10.77.0.42")
	rCall1.Header.Set("x-api-key", secCap)
	wCall1 := httptest.NewRecorder()
	env.handler.ServeHTTP(wCall1, rCall1)
	if wCall1.Code != 200 {
		t.Fatalf("first capped call failed: %d %s", wCall1.Code, wCall1.Body.String())
	}

	rCall2 := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	rCall2.RemoteAddr = "127.0.0.1:1234"
	rCall2.Header.Set("X-Forwarded-For", "10.77.0.42")
	rCall2.Header.Set("x-api-key", secCap)
	wCall2 := httptest.NewRecorder()
	env.handler.ServeHTTP(wCall2, rCall2)
	if wCall2.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 when token quota exhausted, got %d %s", wCall2.Code, wCall2.Body.String())
	}

	// 5. Customer PATCH /console/tokens/{id} disables and expires token, invalidating cache immediately
	rPatch := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/console/tokens/%d", tokCap.ID), strings.NewReader(`{"enabled":false,"quota_limit_micro":1000000}`))
	rPatch.AddCookie(env.sessionCookie(env.custA))
	wPatch := httptest.NewRecorder()
	env.handler.ServeHTTP(wPatch, rPatch)
	if wPatch.Code != 200 {
		t.Fatalf("PATCH /console/tokens/{id} failed: %d %s", wPatch.Code, wPatch.Body.String())
	}
	callsBeforeDisabled := upstreamCalls
	rDis := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	rDis.RemoteAddr = "127.0.0.1:1234"
	rDis.Header.Set("X-Forwarded-For", "10.77.0.42")
	rDis.Header.Set("x-api-key", secCap)
	wDis := httptest.NewRecorder()
	env.handler.ServeHTTP(wDis, rDis)
	if wDis.Code == 200 || upstreamCalls != callsBeforeDisabled {
		t.Fatalf("disabled token MUST be rejected immediately without upstream hit: code=%d calls=%d/%d", wDis.Code, upstreamCalls, callsBeforeDisabled)
	}

	// 6. Expired token rejected
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	rExpPatch := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/console/tokens/%d", tokCap.ID), strings.NewReader(fmt.Sprintf(`{"enabled":true,"expired_at":%q}`, past)))
	rExpPatch.AddCookie(env.sessionCookie(env.custA))
	wExpPatch := httptest.NewRecorder()
	env.handler.ServeHTTP(wExpPatch, rExpPatch)
	if wExpPatch.Code != 200 {
		t.Fatalf("PATCH expired_at failed: %d %s", wExpPatch.Code, wExpPatch.Body.String())
	}
	rExpCall := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rExpCall.RemoteAddr = "127.0.0.1:1234"
	rExpCall.Header.Set("X-Forwarded-For", "10.77.0.42")
	rExpCall.Header.Set("Authorization", "Bearer "+secCap)
	wExpCall := httptest.NewRecorder()
	env.handler.ServeHTTP(wExpCall, rExpCall)
	if wExpCall.Code == 200 {
		t.Fatalf("expired token MUST be rejected, got 200")
	}
}

func TestV2ChannelWeightModelMappingAndTest(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	seenByCh := map[int64]int{}
	seenTargetModels := map[string]int{}
	up := fakeUpstream{fn: func(ctx context.Context, req ports.UpstreamRequest, onEvent func(ports.UpstreamEvent, protocol.EventClass) error) (ports.UpstreamResult, error) {
		mu.Lock()
		seenByCh[req.Channel.ID]++
		seenTargetModels[req.TargetModel]++
		mu.Unlock()
		return ports.UpstreamResult{
			StatusCode:   200,
			Body:         []byte(`{"id":"c","object":"chat.completion","model":"` + req.TargetModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"mapped"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5}}`),
			Usage:        billing.Usage{InputTokens: 5, OutputTokens: 5},
			HasUsage:     true,
			FirstByteHit: true,
		}, nil
	}}
	env := newTestEnv(t, up, t.TempDir())
	admActor := admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}
	_, _ = env.recharger.Credit(ctx, env.custA.ID, 5_000_000, "recharge", "topup", env.adminCust.ID, "127.0.0.1", "r1")

	_ = env.admSvc.ReplaceGroupModels(ctx, admActor, env.grp.ID, []group.ModelRate{
		{ModelID: "alias-gpt", InputMicroPerMillion: 1_000_000, OutputMicroPerMillion: 2_000_000},
	})
	ch1, _ := env.admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "pool-1", Protocol: channel.ProtocolOpenAI, BaseURL: "https://api.openai.com", APIKey: "sk-1",
		Models: []string{"alias-gpt"}, Weight: 30, ModelMapping: map[string]string{"alias-gpt": "real-upstream-a"}, SupportsUsage: true, Priority: 10,
	})
	ch2, _ := env.admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "pool-2", Protocol: channel.ProtocolOpenAI, BaseURL: "https://api.openai.com", APIKey: "sk-2",
		Models: []string{"alias-gpt"}, Weight: 10, ModelMapping: map[string]string{"alias-gpt": "real-upstream-b"}, SupportsUsage: true, Priority: 10,
	})
	_ = env.admSvc.ReplaceGroupChannels(ctx, admActor, env.grp.ID, []int64{ch1.ID, ch2.ID})

	for i := 0; i < 40; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias-gpt","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+env.tokASec)
		w := httptest.NewRecorder()
		env.handler.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("call %d failed: %d %s", i, w.Code, w.Body.String())
		}
	}
	if seenByCh[ch1.ID] == 0 || seenByCh[ch2.ID] == 0 {
		t.Fatalf("expected both equal-priority weighted channels to receive traffic, got %+v", seenByCh)
	}
	if seenTargetModels["real-upstream-a"] == 0 || seenTargetModels["real-upstream-b"] == 0 || seenTargetModels["alias-gpt"] != 0 {
		t.Fatalf("model_mapping must rewrite alias-gpt upstream, got %+v", seenTargetModels)
	}

	// TestChannelModel endpoint
	rTest := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/v1/channels/%d/test", ch1.ID), strings.NewReader(`{"model":"alias-gpt"}`))
	rTest.AddCookie(env.sessionCookie(env.adminCust))
	wTest := httptest.NewRecorder()
	env.handler.ServeHTTP(wTest, rTest)
	if wTest.Code != 200 || !strings.Contains(wTest.Body.String(), `"ok":true`) || !strings.Contains(wTest.Body.String(), `"real-upstream-a"`) {
		t.Fatalf("POST /admin/v1/channels/{id}/test failed: %d %s", wTest.Code, wTest.Body.String())
	}
}

func TestV2SelfRegisterAntiAbusePricingAffRedeemOptions(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil, t.TempDir())
	admCookie := env.sessionCookie(env.adminCust)
	admActor := admin.Actor{CustomerID: env.adminCust.ID, Role: customer.RoleAdmin}

	// Private group must NOT appear on public /console/pricing
	privGrp, _ := env.admSvc.CreateGroup(ctx, admActor, group.Group{Name: "private-vip", IsPublic: false, PriceRatioPermille: 500, ConcurrencyMax: 5})
	_ = env.admSvc.ReplaceGroupModels(ctx, admActor, privGrp.ID, []group.ModelRate{{ModelID: "secret-internal-model", InputMicroPerMillion: 100, OutputMicroPerMillion: 100}})

	rPrice := httptest.NewRequest(http.MethodGet, "/console/pricing", nil)
	wPrice := httptest.NewRecorder()
	env.handler.ServeHTTP(wPrice, rPrice)
	if wPrice.Code != 200 || !strings.Contains(wPrice.Body.String(), "claude-test") || strings.Contains(wPrice.Body.String(), "secret-internal-model") || strings.Contains(wPrice.Body.String(), "channel_ids") {
		t.Fatalf("public pricing visibility/sanitization failed: %d %s", wPrice.Code, wPrice.Body.String())
	}

	// Configure system options dynamically
	optsBody := fmt.Sprintf(`{"site_name":"MyCloud","site_notice":"v2 Ready","register_enabled":true,"register_require_email":true,"register_require_invite":false,"register_default_group_id":%d,"register_gift_micro":250000,"register_ip_limit_per_hour":2,"register_gift_max_per_ip_day":1,"aff_enabled":true,"aff_commission_permille":150}`, env.grp.ID)
	rOpts := httptest.NewRequest(http.MethodPut, "/admin/v1/options", strings.NewReader(optsBody))
	rOpts.AddCookie(admCookie)
	wOpts := httptest.NewRecorder()
	env.handler.ServeHTTP(wOpts, rOpts)
	if wOpts.Code != 200 {
		t.Fatalf("PUT /admin/v1/options failed: %d %s", wOpts.Code, wOpts.Body.String())
	}
	rSite := httptest.NewRequest(http.MethodGet, "/console/site", nil)
	wSite := httptest.NewRecorder()
	env.handler.ServeHTTP(wSite, rSite)
	if wSite.Code != 200 || !strings.Contains(wSite.Body.String(), `"MyCloud"`) || !strings.Contains(wSite.Body.String(), `"v2 Ready"`) {
		t.Fatalf("GET /console/site failed: %d %s", wSite.Code, wSite.Body.String())
	}

	// User1 registers with email from IP 203.0.113.50 -> gets gift + session cookie + aff_code
	rReg1 := httptest.NewRequest(http.MethodPost, "/console/register", strings.NewReader(`{"name":"user1","email":"User1@Example.com","password":"password123"}`))
	rReg1.RemoteAddr = "203.0.113.50:1001"
	wReg1 := httptest.NewRecorder()
	env.handler.ServeHTTP(wReg1, rReg1)
	if wReg1.Code != http.StatusCreated {
		t.Fatalf("register user1 failed: %d %s", wReg1.Code, wReg1.Body.String())
	}
	var reg1Resp struct {
		CustomerID int64  `json:"customer_id"`
		AffCode    string `json:"aff_code"`
		GiftMicro  int64  `json:"gift_micro"`
	}
	_ = json.Unmarshal(wReg1.Body.Bytes(), &reg1Resp)
	if reg1Resp.GiftMicro != 250_000 || reg1Resp.AffCode == "" || len(wReg1.Result().Cookies()) == 0 {
		t.Fatalf("unexpected reg1 response: %+v cookies=%d", reg1Resp, len(wReg1.Result().Cookies()))
	}
	u1Cookie := wReg1.Result().Cookies()[0]

	// User2 registers from SAME IP with User1's invite_code -> gift MUST be 0 (anti-abuse cap=1/day), account active!
	rReg2 := httptest.NewRequest(http.MethodPost, "/console/register", strings.NewReader(fmt.Sprintf(`{"name":"user2","email":"user2@example.com","password":"password123","invite_code":%q}`, reg1Resp.AffCode)))
	rReg2.RemoteAddr = "203.0.113.50:1002"
	wReg2 := httptest.NewRecorder()
	env.handler.ServeHTTP(wReg2, rReg2)
	if wReg2.Code != http.StatusCreated {
		t.Fatalf("register user2 failed: %d %s", wReg2.Code, wReg2.Body.String())
	}
	var reg2Resp struct {
		GiftMicro int64 `json:"gift_micro"`
	}
	_ = json.Unmarshal(wReg2.Body.Bytes(), &reg2Resp)
	if reg2Resp.GiftMicro != 0 {
		t.Fatalf("expected 0 gift for 2nd registration on same IP within 24h, got %d", reg2Resp.GiftMicro)
	}
	u2Cookie := wReg2.Result().Cookies()[0]

	// 3rd registration from SAME IP within 1h -> 429 rate_limited
	rReg3 := httptest.NewRequest(http.MethodPost, "/console/register", strings.NewReader(`{"name":"user3","email":"user3@example.com","password":"password123"}`))
	rReg3.RemoteAddr = "203.0.113.50:1003"
	wReg3 := httptest.NewRecorder()
	env.handler.ServeHTTP(wReg3, rReg3)
	if wReg3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 IP register limit on 3rd attempt, got %d %s", wReg3.Code, wReg3.Body.String())
	}

	// User1 logs in via EMAIL, then changes password (invalidating old cookie)
	rLogEmail := httptest.NewRequest(http.MethodPost, "/console/login", strings.NewReader(`{"name":"user1@example.com","password":"password123"}`))
	wLogEmail := httptest.NewRecorder()
	env.handler.ServeHTTP(wLogEmail, rLogEmail)
	if wLogEmail.Code != 200 {
		t.Fatalf("login by email failed: %d %s", wLogEmail.Code, wLogEmail.Body.String())
	}
	rChPw := httptest.NewRequest(http.MethodPost, "/console/password", strings.NewReader(`{"old_password":"password123","new_password":"newpassword456"}`))
	rChPw.AddCookie(u1Cookie)
	wChPw := httptest.NewRecorder()
	env.handler.ServeHTTP(wChPw, rChPw)
	if wChPw.Code != 200 {
		t.Fatalf("POST /console/password failed: %d %s", wChPw.Code, wChPw.Body.String())
	}
	rOldUse := httptest.NewRequest(http.MethodGet, "/console/me", nil)
	rOldUse.AddCookie(u1Cookie)
	wOldUse := httptest.NewRecorder()
	env.handler.ServeHTTP(wOldUse, rOldUse)
	if wOldUse.Code != http.StatusUnauthorized {
		t.Fatalf("old session cookie MUST be invalidated after password change, got %d", wOldUse.Code)
	}

	// Admin generates 2 redemption codes (10.00 Yuan each), disables 2nd, User2 redeems 1st -> triggers 15% Aff reward (1.50 Yuan) to User1!
	rGen := httptest.NewRequest(http.MethodPost, "/admin/v1/redemptions", strings.NewReader(`{"name":"promo","amount_yuan":"10.00","count":2}`))
	rGen.AddCookie(admCookie)
	wGen := httptest.NewRecorder()
	env.handler.ServeHTTP(wGen, rGen)
	if wGen.Code != http.StatusCreated {
		t.Fatalf("generate redemptions failed: %d %s", wGen.Code, wGen.Body.String())
	}
	var genResp struct {
		Items []ports.RedemptionCode `json:"items"`
	}
	_ = json.Unmarshal(wGen.Body.Bytes(), &genResp)
	if len(genResp.Items) != 2 {
		t.Fatalf("expected 2 redemption codes, got %d", len(genResp.Items))
	}
	rDisRd := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/v1/redemptions/%d/disable", genResp.Items[1].ID), nil)
	rDisRd.AddCookie(admCookie)
	wDisRd := httptest.NewRecorder()
	env.handler.ServeHTTP(wDisRd, rDisRd)
	if wDisRd.Code != 200 {
		t.Fatalf("disable redemption failed: %d %s", wDisRd.Code, wDisRd.Body.String())
	}

	// User2 cannot redeem disabled code
	rRedBad := httptest.NewRequest(http.MethodPost, "/console/redeem", strings.NewReader(fmt.Sprintf(`{"code":%q}`, genResp.Items[1].Code)))
	rRedBad.AddCookie(u2Cookie)
	wRedBad := httptest.NewRecorder()
	env.handler.ServeHTTP(wRedBad, rRedBad)
	if wRedBad.Code != http.StatusConflict {
		t.Fatalf("expected 409 for disabled redemption code, got %d %s", wRedBad.Code, wRedBad.Body.String())
	}

	// User2 redeems active code #0
	rRed := httptest.NewRequest(http.MethodPost, "/console/redeem", strings.NewReader(fmt.Sprintf(`{"code":%q}`, genResp.Items[0].Code)))
	rRed.AddCookie(u2Cookie)
	wRed := httptest.NewRecorder()
	env.handler.ServeHTTP(wRed, rRed)
	if wRed.Code != 200 || !strings.Contains(wRed.Body.String(), `"balance_micro":10000000`) || !strings.Contains(wRed.Body.String(), `"aff_reward_micro":1500000`) {
		t.Fatalf("redeem code failed: %d %s", wRed.Code, wRed.Body.String())
	}

	// User1's new session checks /console/aff
	u1NewCookie := wChPw.Result().Cookies()[0]
	rAff := httptest.NewRequest(http.MethodGet, "/console/aff", nil)
	rAff.AddCookie(u1NewCookie)
	wAff := httptest.NewRecorder()
	env.handler.ServeHTTP(wAff, rAff)
	if wAff.Code != 200 || !strings.Contains(wAff.Body.String(), `"invited_count":1`) || !strings.Contains(wAff.Body.String(), `"aff_total_micro":1500000`) {
		t.Fatalf("GET /console/aff mismatch: %d %s", wAff.Code, wAff.Body.String())
	}
}

func TestBinarySessionCookieAndAdminLoginIsolation(t *testing.T) {
	env := newTestEnv(t, nil, "")

	// 1) Reserved privileged usernames cannot be self-registered (any case or separator prefix)
	for _, badName := range []string{"admin", "Administrator", "ROOT", "superadmin", "admin_ops", "sysadmin", "root-01"} {
		r := httptest.NewRequest(http.MethodPost, "/console/register",
			strings.NewReader(fmt.Sprintf(`{"name":%q,"email":"spoof@example.com","password":"password123"}`, badName)))
		r.RemoteAddr = "198.51.100.7:1234"
		w := httptest.NewRecorder()
		env.handler.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("reserved username %q must be rejected with 400, got %d %s", badName, w.Code, w.Body.String())
		}
	}

	// 2) SQLi payloads and case-mismatched admin identifier are rejected without info leak
	for _, sqli := range []string{"admin' OR '1'='1", "admin'--", "\" OR 1=1 --", "ADMIN"} {
		r := httptest.NewRequest(http.MethodPost, "/console/admin/login",
			strings.NewReader(fmt.Sprintf(`{"name":%q,"password":"secret123"}`, sqli)))
		r.RemoteAddr = "198.51.100.8:2222"
		w := httptest.NewRecorder()
		env.handler.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("SQLi/case-mismatch admin probe %q must return 401, got %d %s", sqli, w.Code, w.Body.String())
		}
	}

	// 3) Regular customer cannot log into /console/admin/login even with valid password -> 403 + no cookie
	rCustOnAdm := httptest.NewRequest(http.MethodPost, "/console/admin/login",
		strings.NewReader(`{"name":"alice","password":"passwordA"}`))
	rCustOnAdm.RemoteAddr = "198.51.100.9:3333"
	wCustOnAdm := httptest.NewRecorder()
	env.handler.ServeHTTP(wCustOnAdm, rCustOnAdm)
	if wCustOnAdm.Code != http.StatusForbidden {
		t.Fatalf("customer calling /console/admin/login must get 403, got %d %s", wCustOnAdm.Code, wCustOnAdm.Body.String())
	}
	if len(wCustOnAdm.Result().Cookies()) != 0 {
		t.Fatalf("denied admin login must not issue cookies")
	}

	// 4) Admin calling /console/login with portal="customer" is rejected -> 403 + no cookie
	rAdmOnCust := httptest.NewRequest(http.MethodPost, "/console/login",
		strings.NewReader(`{"name":"admin","password":"secret123","portal":"customer"}`))
	rAdmOnCust.RemoteAddr = "198.51.100.10:4444"
	wAdmOnCust := httptest.NewRecorder()
	env.handler.ServeHTTP(wAdmOnCust, rAdmOnCust)
	if wAdmOnCust.Code != http.StatusForbidden {
		t.Fatalf("admin on customer portal must get 403, got %d %s", wAdmOnCust.Code, wAdmOnCust.Body.String())
	}
	if len(wAdmOnCust.Result().Cookies()) != 0 {
		t.Fatalf("portal-blocked admin login must not issue cookies")
	}

	// 5) Customer logs in via customer portal -> receives 88-char binary RGB2 cookie (zero JSON / zero '.')
	rCust := httptest.NewRequest(http.MethodPost, "/console/login",
		strings.NewReader(`{"name":"alice","password":"passwordA","portal":"customer"}`))
	rCust.RemoteAddr = "198.51.100.11:5555"
	wCust := httptest.NewRecorder()
	env.handler.ServeHTTP(wCust, rCust)
	if wCust.Code != http.StatusOK {
		t.Fatalf("customer login failed: %d %s", wCust.Code, wCust.Body.String())
	}
	custCookie := wCust.Result().Cookies()[0]
	if len(custCookie.Value) != 88 || strings.Contains(custCookie.Value, ".") {
		t.Fatalf("expected 88-char packed binary cookie without '.', got len=%d %q", len(custCookie.Value), custCookie.Value)
	}
	rawCust, err := base64.RawURLEncoding.DecodeString(custCookie.Value)
	if err != nil || len(rawCust) != 66 || string(rawCust[:4]) != "RGB2" || rawCust[4] != 2 || rawCust[13] != 'C' {
		t.Fatalf("unexpected binary session frame header/role: err=%v len=%d header=%q", err, len(rawCust), rawCust[:5])
	}

	// Tamper role byte 'C' -> 'A' in binary frame -> Verify & RequireAuth must reject
	tampered := append([]byte(nil), rawCust...)
	tampered[13] = 'A'
	tamperedToken := base64.RawURLEncoding.EncodeToString(tampered)
	if _, err := env.signer.Verify(tamperedToken); err == nil {
		t.Fatalf("tampered role byte in binary frame MUST fail HMAC verification")
	}
	if _, err := env.signer.Verify("eyJjaWQiOjEsInJvbGUiOiJhZG1pbiJ9.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); err == nil {
		t.Fatalf("legacy JSON-style cookie MUST be rejected")
	}

	// Signed cookie whose binary role ('A') disagrees with DB role ('customer') MUST fail RequireAuth
	mismatchedTok, err := env.signer.Sign(ports.SessionClaims{
		CustomerID:   env.custA.ID,
		Role:         customer.RoleAdmin,
		TokenVersion: env.custA.TokenVersion,
		ExpiresAt:    time.Now().UTC().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("sign failed: %v", err)
	}
	rMis := httptest.NewRequest(http.MethodGet, "/console/me", nil)
	rMis.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: mismatchedTok})
	wMis := httptest.NewRecorder()
	env.handler.ServeHTTP(wMis, rMis)
	if wMis.Code != http.StatusUnauthorized {
		t.Fatalf("role-mismatched binary cookie must be rejected 401, got %d %s", wMis.Code, wMis.Body.String())
	}

	// 6) Genuine admin logs in via /console/admin/login -> gets 'A' binary cookie & sees audit trail
	rAdm := httptest.NewRequest(http.MethodPost, "/console/admin/login",
		strings.NewReader(`{"name":"admin","password":"secret123"}`))
	rAdm.RemoteAddr = "198.51.100.12:6666"
	wAdm := httptest.NewRecorder()
	env.handler.ServeHTTP(wAdm, rAdm)
	if wAdm.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", wAdm.Code, wAdm.Body.String())
	}
	admCookie := wAdm.Result().Cookies()[0]
	rawAdm, err := base64.RawURLEncoding.DecodeString(admCookie.Value)
	if err != nil || len(rawAdm) != 66 || rawAdm[13] != 'A' {
		t.Fatalf("expected admin binary role 'A', got %v len=%d", err, len(rawAdm))
	}
	rOpts := httptest.NewRequest(http.MethodGet, "/admin/v1/options", nil)
	rOpts.AddCookie(admCookie)
	wOpts := httptest.NewRecorder()
	env.handler.ServeHTTP(wOpts, rOpts)
	if wOpts.Code != http.StatusOK {
		t.Fatalf("admin /admin/v1/options failed: %d %s", wOpts.Code, wOpts.Body.String())
	}
	rAudit := httptest.NewRequest(http.MethodGet, "/admin/v1/audit-logs", nil)
	rAudit.AddCookie(admCookie)
	wAudit := httptest.NewRecorder()
	env.handler.ServeHTTP(wAudit, rAudit)
	if wAudit.Code != http.StatusOK || !strings.Contains(wAudit.Body.String(), "auth.admin_login_denied") || !strings.Contains(wAudit.Body.String(), `"auth.admin_login"`) {
		t.Fatalf("expected admin login & denied audit entries, got %d %s", wAudit.Code, wAudit.Body.String())
	}
}


