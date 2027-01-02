package tests

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/monikalnbo/relay-gateway/internal/application/admin"
	"github.com/monikalnbo/relay-gateway/internal/application/gateway"
	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/application/recharge"
	"github.com/monikalnbo/relay-gateway/internal/application/settlement"
	"github.com/monikalnbo/relay-gateway/internal/application/worker"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/group"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/config"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/crypto"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/postgres"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/queue"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/redis"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/upstream"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/console"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/httpapi"
	"github.com/monikalnbo/relay-gateway/internal/observability"
)

// TestRealPostgresAndRedisEndToEnd 在真实 PostgreSQL 16 + Redis 7 容器上验证全链路：
// DDL、Lua 脚本（A1/A2/A3 租约）、并行竞态压测、分组统筹、统计聚合、按月分区与 DEFAULT 迁移、C1/C2 轮换。
func TestRealPostgresAndRedisEndToEnd(t *testing.T) {
	pgDSN := os.Getenv("RELAY_TEST_PG_DSN")
	redisAddr := os.Getenv("RELAY_TEST_REDIS_ADDR")
	if pgDSN == "" || redisAddr == "" {
		t.Skip("RELAY_TEST_PG_DSN / RELAY_TEST_REDIS_ADDR 未设置，跳过真实容器集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. 执行 DDL
	rawDB, err := sql.Open("postgres", pgDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	ddl, err := os.ReadFile(filepath.Join("..", "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("execute 0001_init.sql failed: %v", err)
	}
	ddl2, err := os.ReadFile(filepath.Join("..", "migrations", "0002_newapi_parity.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := rawDB.ExecContext(ctx, string(ddl2)); err != nil {
			t.Fatalf("execute 0002_newapi_parity.sql pass %d failed: %v", i+1, err)
		}
	}

	pgStore, err := postgres.New(ctx, pgDSN, 20, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer pgStore.Close()

	rdb, err := redis.New(ctx, redisAddr, "", 0, 3600, filepath.Join("..", "scripts", "redis"))
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()

	// 2. 启动本地测试上游 SSE/JSON 服务器（允许 insecure local）
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models", "/v1beta/models":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-live"}]}`))
		case "/v1/messages":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"id":"msg_pg","type":"message","role":"assistant","model":"claude-live","content":[{"type":"text","text":"real-pg-ok"}],"usage":{"input_tokens":100,"output_tokens":50}}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"id":"chatcmpl_pg","object":"chat.completion","model":"gpt-live","choices":[{"index":0,"message":{"role":"assistant","content":"oai-pg-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":10}}`))
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5,0.6]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":10,"total_tokens":10}}`))
		case "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"id":"resp_live_123","object":"response","output_text":"ok","usage":{"input_tokens":20,"output_tokens":10}}`))
		case "/v1beta/models/gemini-live-real:generateContent":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"gemini-pg-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":8,"totalTokenCount":20}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer upSrv.Close()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	krPath := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(krPath, []byte(fmt.Sprintf("%x", key)), 0400); err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.LoadKeyringFromFile(krPath)
	if err != nil {
		t.Fatal(err)
	}
	signer := crypto.NewSessionSigner(kr.DeriveSessionSecret())
	hasher := &crypto.BcryptHasher{Cost: 4}
	metrics := observability.NewMetrics()
	idGen := crypto.NewIDGenerator()
	q, err := queue.NewFileQueue(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	upClient := upstream.New(kr, nil, 5*time.Second, 5*time.Second, true)

	settler := &settlement.Settler{Ledger: pgStore, Customers: pgStore, Admission: rdb, Queue: q, Metrics: metrics, MaxPending: 100}
	recharger := &recharge.Recharger{Ledger: pgStore, Customers: pgStore, Admission: rdb, Audit: pgStore.Audit(), Options: pgStore.Options()}
	admSvc := &admin.Admin{
		Customers: pgStore, Tokens: pgStore.Tokens(), Groups: pgStore.Groups(), Channels: pgStore.Channels(),
		Audit: pgStore.Audit(), Options: pgStore.Options(), Redemptions: pgStore.Redemptions(),
		Admission: rdb, Upstream: upClient, Cipher: kr, Hasher: hasher, GiftMicro: money.SignupGift,
	}
	gw := &gateway.Gateway{
		Customers: pgStore, Tokens: pgStore.Tokens(), Groups: pgStore.Groups(), Channels: pgStore.Channels(),
		ResponseRoutes: pgStore.ResponseRoutes(), Ledger: pgStore, Admission: rdb, Upstream: upClient,
		Settler: settler, Converter: protocol.NewConverter(), IDGen: idGen, Metrics: metrics,
		DefaultMaxTokens: 4096, DisconnectBytesPTok: 2, CircuitThreshold: 5, CircuitCooldown: 30 * time.Second,
	}
	trusted, _ := config.ParseAndValidateTrustedProxies([]string{"127.0.0.1/32"})
	cons := &console.Handler{
		Customers: pgStore, Tokens: pgStore.Tokens(), Groups: pgStore.Groups(), Channels: pgStore.Channels(),
		Ledger: pgStore, Stats: pgStore.Stats(), Audit: pgStore.Audit(), Options: pgStore.Options(), Redemptions: pgStore.Redemptions(),
		Admission: rdb, Queue: q, Admin: admSvc, Recharger: recharger, Hasher: hasher, Signer: signer, Metrics: metrics,
		SessionTTL: time.Hour, ReqIDFn: func(r *http.Request) requestid.ID { return httpapi.RequestIDFromContext(r.Context()) },
	}
	srv := &httpapi.Server{Gateway: gw, Console: cons, IDGen: idGen, TrustedProxies: trusted, WebDir: filepath.Join("..", "web")}
	cons.ClientIPFn = srv.ClientIP
	handler, err := srv.Handler()
	if err != nil {
		t.Fatal(err)
	}

	// 3. 测试行落入 DEFAULT 分区后，EnsureMonthlyPartitions 能无错迁移并建好分区（D1）
	_ = pgStore.InsertCallRecord(ctx, ports.CallRecord{
		RequestID: "0000-0000-0000-0001", CustomerID: 9999, TokenID: 9999,
		Protocol: protocol.KindAnthropicMessages, Model: "pre-part", Status: "ok", CreatedAt: time.Now().UTC(),
	})
	partTask := &worker.PartitionTask{Ledger: pgStore, Metrics: metrics}
	if err := partTask.Run(ctx); err != nil {
		t.Fatalf("partition task with existing default row failed: %v", err)
	}
	if defCnt, err := pgStore.DefaultPartitionCount(ctx); err != nil || defCnt != 0 {
		t.Fatalf("expected 0 rows left in default partition after migration, got cnt=%d err=%v", defCnt, err)
	}

	// 4. 创建管理员、两个分组、两个渠道（Anthropic + OpenAI）、两个客户、令牌
	admHash, _ := hasher.Hash("admin-pass-123")
	admCust, err := pgStore.Create(ctx, customer.Customer{
		Name: "live-admin", PasswordHash: admHash, Role: customer.RoleAdmin, Status: customer.StatusActive, TokenVersion: 1,
	}, money.SignupGift)
	if err != nil {
		t.Fatal(err)
	}
	admActor := admin.Actor{CustomerID: admCust.ID, Role: customer.RoleAdmin}

	gStd, err := admSvc.CreateGroup(ctx, admActor, group.Group{Name: "std", PriceRatioPermille: 1000, ConcurrencyMax: 3, ArrearsLimitMicro: 0, DefaultMaxTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	gVip, err := admSvc.CreateGroup(ctx, admActor, group.Group{Name: "vip", PriceRatioPermille: 500, ConcurrencyMax: 10, ArrearsLimitMicro: 500_000, DefaultMaxTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	_ = admSvc.ReplaceGroupModels(ctx, admActor, gStd.ID, []group.ModelRate{
		{ModelID: "claude-live", InputMicroPerMillion: 10_000_000, OutputMicroPerMillion: 20_000_000},
	})
	_ = admSvc.ReplaceGroupModels(ctx, admActor, gVip.ID, []group.ModelRate{
		{ModelID: "claude-live", InputMicroPerMillion: 10_000_000, OutputMicroPerMillion: 20_000_000},
		{ModelID: "gpt-live", InputMicroPerMillion: 10_000_000, OutputMicroPerMillion: 20_000_000},
	})

	chAnth, err := admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "anth-live", Protocol: channel.ProtocolAnthropic, BaseURL: upSrv.URL, APIKey: "sk-up-anth", Models: []string{"claude-live"}, SupportsUsage: true, Priority: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	chOai, err := admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "oai-live", Protocol: channel.ProtocolOpenAI, BaseURL: upSrv.URL, APIKey: "sk-up-oai", Models: []string{"gpt-live"}, SupportsUsage: true, Priority: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = admSvc.ReplaceGroupChannels(ctx, admActor, gStd.ID, []int64{chAnth.ID})
	_ = admSvc.ReplaceGroupChannels(ctx, admActor, gVip.ID, []int64{chAnth.ID, chOai.ID})

	alice, err := admSvc.CreateCustomer(ctx, admActor, admin.CreateCustomerInput{Name: "live-alice", Password: "password123", Role: customer.RoleCustomer, GroupID: gStd.ID, Note: "VIP试客户"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := admSvc.CreateCustomer(ctx, admActor, admin.CreateCustomerInput{Name: "live-bob", Password: "password123", Role: customer.RoleCustomer, GroupID: gVip.ID})
	if err != nil {
		t.Fatal(err)
	}
	// 给 alice 充值 10 元
	if _, err := recharger.Credit(ctx, alice.ID, 10_000_000, "recharge", "测试充值", admCust.ID, "127.0.0.1", ""); err != nil {
		t.Fatal(err)
	}

	tokAlice, tokAliceSec, err := admSvc.CreateToken(ctx, alice.ID, "alice-main", []int64{gStd.ID}, 0, -1, admActor)
	if err != nil {
		t.Fatal(err)
	}
	_, tokBobSec, err := admSvc.CreateToken(ctx, bob.ID, "bob-main", []int64{gVip.ID}, 0, -1, admActor)
	if err != nil {
		t.Fatal(err)
	}

	// 5. 并发竞态压测：6 个并发请求打 alice（concurrency_max=3，初始充值 10.1 元，单次扣费 2000 微元）
	var wg sync.WaitGroup
	var okCnt, busyCnt atomic.Int64
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-live","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("x-api-key", tokAliceSec)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
				okCnt.Add(1)
			case 529:
				busyCnt.Add(1)
			default:
				t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	if okCnt.Load() == 0 {
		t.Fatal("expected concurrent requests to succeed")
	}

	// 验证 PG 账本余额与 Redis 实时余额绝对一致
	alicePG, _ := pgStore.GetByID(ctx, alice.ID)
	aliceRedis, err := rdb.Balance(ctx, alice.ID)
	if err != nil || alicePG.Balance != aliceRedis {
		t.Fatalf("balance mismatch PG=%d Redis=%d err=%v", alicePG.Balance, aliceRedis, err)
	}
	// 单次 cost = (100*10M + 50*20M) * 1000 / 1e9 = 2000 微元
	wantBal := money.SignupGift + 10_000_000 - money.MicroYuan(okCnt.Load()*2000)
	if alicePG.Balance != wantBal {
		t.Fatalf("expected exact PG balance %d, got %d (ok=%d)", wantBal, alicePG.Balance, okCnt.Load())
	}

	// 6. 验证 Responses previous_response_id 在真实 PG 跨客户隔离（B1）
	rResp := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"gpt-live","input":"hello"}`))
	rResp.Header.Set("Authorization", "Bearer "+tokBobSec)
	wResp := httptest.NewRecorder()
	handler.ServeHTTP(wResp, rResp)
	if wResp.Code != 200 {
		t.Fatalf("bob responses call failed: %d %s", wResp.Code, wResp.Body.String())
	}
	// 把 alice 加入 vip 组后尝试盗用 bob 的 resp_live_123 -> 必须 404
	if err := admSvc.SetCustomerGroups(ctx, admActor, alice.ID, []int64{gStd.ID, gVip.ID}, gStd.ID); err != nil {
		t.Fatal(err)
	}
	rSteal := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"gpt-live","previous_response_id":"resp_live_123","input":"steal"}`))
	rSteal.Header.Set("Authorization", "Bearer "+tokAliceSec)
	wSteal := httptest.NewRecorder()
	handler.ServeHTTP(wSteal, rSteal)
	// tokAliceSec 只绑定 gStd（不含 gpt-live -> 403）或如果绑定了 gVip -> 404，均不能成功透传
	if wSteal.Code == 200 {
		t.Fatalf("alice MUST NOT hijack bob's previous_response_id")
	}

	// 7. 验证真实 PG 细粒度统计管理接口 /admin/v1/stats/overview + /admin/v1/customers/{id} + /admin/v1/groups/{id}
	admTok, _ := signer.Sign(ports.SessionClaims{CustomerID: admCust.ID, Role: customer.RoleAdmin, TokenVersion: admCust.TokenVersion, ExpiresAt: time.Now().Add(time.Hour).Unix()})
	admCookie := &http.Cookie{Name: console.SessionCookieName, Value: admTok}

	rStats := httptest.NewRequest(http.MethodGet, "/admin/v1/stats/overview?days=30", nil)
	rStats.AddCookie(admCookie)
	wStats := httptest.NewRecorder()
	handler.ServeHTTP(wStats, rStats)
	if wStats.Code != 200 {
		t.Fatalf("stats overview failed: %d %s", wStats.Code, wStats.Body.String())
	}
	var ov ports.StatsOverview
	if err := json.Unmarshal(wStats.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Summary.TotalCalls < okCnt.Load()+1 || len(ov.ByGroup) < 2 || len(ov.ByCustomer) < 2 || len(ov.ByToken) < 2 || len(ov.ByModel) < 2 || len(ov.ByChannel) < 2 {
		t.Fatalf("unexpected live stats breakdown: %+v", ov.Summary)
	}

	// 7b. 客户侧统计 /console/stats（验证仅包含本人用量）
	aliceFresh, err := pgStore.GetByID(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	aliceTok, _ := signer.Sign(ports.SessionClaims{CustomerID: aliceFresh.ID, Role: customer.RoleCustomer, TokenVersion: aliceFresh.TokenVersion, ExpiresAt: time.Now().Add(time.Hour).Unix()})
	aliceCookie := &http.Cookie{Name: console.SessionCookieName, Value: aliceTok}
	rCStats := httptest.NewRequest(http.MethodGet, "/console/stats?days=30", nil)
	rCStats.AddCookie(aliceCookie)
	wCStats := httptest.NewRecorder()
	handler.ServeHTTP(wCStats, rCStats)
	if wCStats.Code != 200 {
		t.Fatalf("console stats failed: %d %s", wCStats.Code, wCStats.Body.String())
	}
	var cOv ports.StatsOverview
	if err := json.Unmarshal(wCStats.Body.Bytes(), &cOv); err != nil {
		t.Fatal(err)
	}
	if cOv.Summary.OKCalls != okCnt.Load() || cOv.Summary.BusyCalls != busyCnt.Load() || cOv.Summary.TotalCalls != okCnt.Load()+busyCnt.Load() {
		t.Fatalf("console stats must scope to alice (ok=%d busy=%d), got %+v", okCnt.Load(), busyCnt.Load(), cOv.Summary)
	}

	// 7c. 客户详情 /admin/v1/customers/{id} & 分组详情 /admin/v1/groups/{id} & 全局账单 /admin/v1/bills
	rCustDet := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/admin/v1/customers/%d", alice.ID), nil)
	rCustDet.AddCookie(admCookie)
	wCustDet := httptest.NewRecorder()
	handler.ServeHTTP(wCustDet, rCustDet)
	if wCustDet.Code != 200 || !strings.Contains(wCustDet.Body.String(), "VIP试客户") {
		t.Fatalf("customer detail failed: %d %s", wCustDet.Code, wCustDet.Body.String())
	}

	rGrpDet := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/admin/v1/groups/%d", gVip.ID), nil)
	rGrpDet.AddCookie(admCookie)
	wGrpDet := httptest.NewRecorder()
	handler.ServeHTTP(wGrpDet, rGrpDet)
	if wGrpDet.Code != 200 || !strings.Contains(wGrpDet.Body.String(), "live-bob") {
		t.Fatalf("group detail failed: %d %s", wGrpDet.Code, wGrpDet.Body.String())
	}

	rBills := httptest.NewRequest(http.MethodGet, "/admin/v1/bills?days=30&limit=50", nil)
	rBills.AddCookie(admCookie)
	wBills := httptest.NewRecorder()
	handler.ServeHTTP(wBills, rBills)
	if wBills.Code != 200 {
		t.Fatalf("admin bills failed: %d %s", wBills.Code, wBills.Body.String())
	}
	var billsResp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(wBills.Body.Bytes(), &billsResp); err != nil || len(billsResp.Items) < int(okCnt.Load())+1 {
		t.Fatalf("expected >= %d global bills, got %d err=%v", okCnt.Load()+1, len(billsResp.Items), err)
	}

	// 7d. 批量调整分组 /admin/v1/customers/batch-group & 组成员设置 /admin/v1/groups/{id}/members & 客户分组设置 /admin/v1/customers/{id}/groups
	rBatch := httptest.NewRequest(http.MethodPost, "/admin/v1/customers/batch-group", strings.NewReader(fmt.Sprintf(`{"customer_ids":[%d],"group_id":%d,"mode":"add"}`, bob.ID, gStd.ID)))
	rBatch.AddCookie(admCookie)
	wBatch := httptest.NewRecorder()
	handler.ServeHTTP(wBatch, rBatch)
	if wBatch.Code != 200 {
		t.Fatalf("batch-group failed: %d %s", wBatch.Code, wBatch.Body.String())
	}
	bobAfterBatch, _ := pgStore.GetByID(ctx, bob.ID)
	if !bobAfterBatch.BelongsToGroup(gStd.ID) || !bobAfterBatch.BelongsToGroup(gVip.ID) {
		t.Fatalf("expected bob in both gStd and gVip after batch-group, got %+v", bobAfterBatch.GroupIDs)
	}

	rMembers := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/admin/v1/groups/%d/members", gStd.ID), strings.NewReader(fmt.Sprintf(`{"customer_ids":[%d,%d]}`, alice.ID, bob.ID)))
	rMembers.AddCookie(admCookie)
	wMembers := httptest.NewRecorder()
	handler.ServeHTTP(wMembers, rMembers)
	if wMembers.Code != 200 {
		t.Fatalf("group members failed: %d %s", wMembers.Code, wMembers.Body.String())
	}

	rCustGrps := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/admin/v1/customers/%d/groups", alice.ID), strings.NewReader(fmt.Sprintf(`{"group_ids":[%d,%d],"primary_group_id":%d}`, gStd.ID, gVip.ID, gVip.ID)))
	rCustGrps.AddCookie(admCookie)
	wCustGrps := httptest.NewRecorder()
	handler.ServeHTTP(wCustGrps, rCustGrps)
	if wCustGrps.Code != 200 {
		t.Fatalf("customer groups PUT failed: %d %s", wCustGrps.Code, wCustGrps.Body.String())
	}
	aliceGrpCheck, _ := pgStore.GetByID(ctx, alice.ID)
	if aliceGrpCheck.GroupID != gVip.ID {
		t.Fatalf("expected alice primary group %d, got %d", gVip.ID, aliceGrpCheck.GroupID)
	}

	// 7e. 管理员编辑令牌 PATCH /admin/v1/tokens/{id} & 渠道探活 POST /admin/v1/channels/{id}/probe
	rPatchTok := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/admin/v1/tokens/%d", tokAlice.ID), strings.NewReader(fmt.Sprintf(`{"name":"alice-updated","group_ids":[%d,%d],"concurrency_max":6,"arrears_limit_micro":1000}`, gStd.ID, gVip.ID)))
	rPatchTok.AddCookie(admCookie)
	wPatchTok := httptest.NewRecorder()
	handler.ServeHTTP(wPatchTok, rPatchTok)
	if wPatchTok.Code != 200 {
		t.Fatalf("patch token failed: %d %s", wPatchTok.Code, wPatchTok.Body.String())
	}
	tokUpdated, _ := pgStore.Tokens().GetByID(ctx, tokAlice.ID)
	if tokUpdated.Name != "alice-updated" || tokUpdated.ConcurrencyMax != 6 || len(tokUpdated.GroupIDs) != 2 {
		t.Fatalf("token update not persisted cleanly: %+v", tokUpdated)
	}

	rProbe := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/v1/channels/%d/probe", chAnth.ID), nil)
	rProbe.AddCookie(admCookie)
	wProbe := httptest.NewRecorder()
	handler.ServeHTTP(wProbe, rProbe)
	if wProbe.Code != 200 || !strings.Contains(wProbe.Body.String(), `"healthy":true`) {
		t.Fatalf("channel probe HTTP failed: %d %s", wProbe.Code, wProbe.Body.String())
	}

	// 7f. Redis SetCustomerVersion 单调递增保护（禁止并发陈旧写回降级 token_version）
	if err := rdb.SetCustomerVersion(ctx, alice.ID, 5); err != nil {
		t.Fatal(err)
	}
	if err := rdb.SetCustomerVersion(ctx, alice.ID, 2); err != nil {
		t.Fatal(err)
	}
	gotVer, okVer, err := rdb.GetCustomerVersion(ctx, alice.ID)
	if err != nil || !okVer || gotVer != 5 {
		t.Fatalf("expected monotonic customer version 5, got %d (ok=%v err=%v)", gotVer, okVer, err)
	}

	// 8. 验证真实 Master Key 轮换 + 渠道密钥双解（C2）
	newVer, reCount, err := admSvc.RotateMasterKey(ctx, admActor, "admin-pass-123")
	if err != nil || newVer != 2 || reCount != 2 {
		t.Fatalf("live Master Key rotation failed: ver=%d count=%d err=%v", newVer, reCount, err)
	}
	// 轮换后重新从磁盘加载密钥环，验证两个渠道仍能解密并探针通过
	reloadedKR, err := crypto.LoadKeyringFromFile(krPath)
	if err != nil {
		t.Fatal(err)
	}
	reloadedUp := upstream.New(reloadedKR, nil, 5*time.Second, 5*time.Second, true)
	chAfter, _ := pgStore.Channels().GetByID(ctx, chAnth.ID)
	if err := reloadedUp.Probe(ctx, chAfter); err != nil {
		t.Fatalf("probe after Master Key rotation & reload failed: %v", err)
	}

	// 9. v2.0 New API 全链路：系统配置、公开定价、自助注册防薅、兑换码+Aff返利、单令牌Redis额度租约、Gemini/Embeddings路由与模型映射测试
	// 9a. 配置公有分组 + 原生 Gemini 渠道（含 model_mapping 与 weight）+ embeddings 模型
	gPub, err := admSvc.CreateGroup(ctx, admActor, group.Group{
		Name: "public-v2", IsPublic: true, PriceRatioPermille: 1000, ConcurrencyMax: 5, ArrearsLimitMicro: 0, DefaultMaxTokens: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = admSvc.ReplaceGroupModels(ctx, admActor, gPub.ID, []group.ModelRate{
		{ModelID: "gemini-alias", InputMicroPerMillion: 1_000_000, OutputMicroPerMillion: 2_000_000},
		{ModelID: "text-embedding-3-small", InputMicroPerMillion: 1_000_000, OutputMicroPerMillion: 0},
		{ModelID: "gpt-live", InputMicroPerMillion: 2_000_000, OutputMicroPerMillion: 4_000_000},
	})
	chGem, err := admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name:          "gem-live",
		Protocol:      channel.ProtocolGemini,
		BaseURL:       upSrv.URL,
		APIKey:        "sk-up-gem",
		Models:        []string{"gemini-alias"},
		Weight:        25,
		ModelMapping:  map[string]string{"gemini-alias": "gemini-live-real"},
		SupportsUsage: true,
		Priority:      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	chEmb, err := admSvc.CreateChannel(ctx, admActor, admin.CreateChannelInput{
		Name: "oai-emb-live", Protocol: channel.ProtocolOpenAI, BaseURL: upSrv.URL, APIKey: "sk-up-emb",
		Models: []string{"gpt-live", "text-embedding-3-small"}, Weight: 10, SupportsUsage: true, Priority: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = admSvc.ReplaceGroupChannels(ctx, admActor, gPub.ID, []int64{chGem.ID, chEmb.ID})

	// 9b. 系统设置热更新 & 公开站点/定价校验
	optsBody := fmt.Sprintf(`{"site_name":"LiveCloud","site_notice":"PG Active","register_enabled":true,"register_require_email":true,"register_require_invite":false,"register_default_group_id":%d,"register_gift_micro":200000,"register_ip_limit_per_hour":2,"register_gift_max_per_ip_day":1,"aff_enabled":true,"aff_commission_permille":100}`, gPub.ID)
	rOpt := httptest.NewRequest(http.MethodPut, "/admin/v1/options", strings.NewReader(optsBody))
	rOpt.AddCookie(admCookie)
	wOpt := httptest.NewRecorder()
	handler.ServeHTTP(wOpt, rOpt)
	if wOpt.Code != 200 {
		t.Fatalf("PUT /admin/v1/options failed: %d %s", wOpt.Code, wOpt.Body.String())
	}

	rPubP := httptest.NewRequest(http.MethodGet, "/console/pricing", nil)
	wPubP := httptest.NewRecorder()
	handler.ServeHTTP(wPubP, rPubP)
	if wPubP.Code != 200 || !strings.Contains(wPubP.Body.String(), "gemini-alias") {
		t.Fatalf("GET /console/pricing failed: %d %s", wPubP.Code, wPubP.Body.String())
	}

	// 9c. 自助注册防薅 + 同 IP 每小时限流 + 邮箱登录 + 改密
	rRg1 := httptest.NewRequest(http.MethodPost, "/console/register", strings.NewReader(`{"name":"pg_u1","email":"pgu1@example.com","password":"password123"}`))
	rRg1.RemoteAddr = "203.0.113.99:1001"
	wRg1 := httptest.NewRecorder()
	handler.ServeHTTP(wRg1, rRg1)
	if wRg1.Code != http.StatusCreated {
		t.Fatalf("PG register user1 failed: %d %s", wRg1.Code, wRg1.Body.String())
	}
	var rg1 struct {
		CustomerID int64  `json:"customer_id"`
		AffCode    string `json:"aff_code"`
		GiftMicro  int64  `json:"gift_micro"`
	}
	_ = json.Unmarshal(wRg1.Body.Bytes(), &rg1)
	if rg1.GiftMicro != 200_000 || rg1.AffCode == "" {
		t.Fatalf("unexpected PG reg1: %+v", rg1)
	}

	rRg2 := httptest.NewRequest(http.MethodPost, "/console/register", strings.NewReader(fmt.Sprintf(`{"name":"pg_u2","email":"pgu2@example.com","password":"password123","invite_code":%q}`, rg1.AffCode)))
	rRg2.RemoteAddr = "203.0.113.99:1002"
	wRg2 := httptest.NewRecorder()
	handler.ServeHTTP(wRg2, rRg2)
	if wRg2.Code != http.StatusCreated || !strings.Contains(wRg2.Body.String(), `"gift_micro":0`) {
		t.Fatalf("PG register user2 anti-abuse gift check failed: %d %s", wRg2.Code, wRg2.Body.String())
	}
	var rg2 struct {
		CustomerID int64 `json:"customer_id"`
	}
	_ = json.Unmarshal(wRg2.Body.Bytes(), &rg2)
	u2Sess := wRg2.Result().Cookies()[0]

	rRg3 := httptest.NewRequest(http.MethodPost, "/console/register", strings.NewReader(`{"name":"pg_u3","email":"pgu3@example.com","password":"password123"}`))
	rRg3.RemoteAddr = "203.0.113.99:1003"
	wRg3 := httptest.NewRecorder()
	handler.ServeHTTP(wRg3, rRg3)
	if wRg3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 3rd PG registration from same IP, got %d", wRg3.Code)
	}

	rEmLogin := httptest.NewRequest(http.MethodPost, "/console/login", strings.NewReader(`{"name":"pgu1@example.com","password":"password123"}`))
	wEmLogin := httptest.NewRecorder()
	handler.ServeHTTP(wEmLogin, rEmLogin)
	if wEmLogin.Code != 200 {
		t.Fatalf("PG login by email failed: %d %s", wEmLogin.Code, wEmLogin.Body.String())
	}

	// 9d. 批量卡密生成 + 客户兑换 + Redis余额与Aff返利同步
	rGen := httptest.NewRequest(http.MethodPost, "/admin/v1/redemptions", strings.NewReader(`{"name":"pg-promo","amount_yuan":"5.00","count":1}`))
	rGen.AddCookie(admCookie)
	wGen := httptest.NewRecorder()
	handler.ServeHTTP(wGen, rGen)
	if wGen.Code != http.StatusCreated {
		t.Fatalf("PG generate redemption failed: %d %s", wGen.Code, wGen.Body.String())
	}
	var genR struct {
		Items []ports.RedemptionCode `json:"items"`
	}
	_ = json.Unmarshal(wGen.Body.Bytes(), &genR)

	rRed := httptest.NewRequest(http.MethodPost, "/console/redeem", strings.NewReader(fmt.Sprintf(`{"code":%q}`, genR.Items[0].Code)))
	rRed.AddCookie(u2Sess)
	wRed := httptest.NewRecorder()
	handler.ServeHTTP(wRed, rRed)
	if wRed.Code != 200 || !strings.Contains(wRed.Body.String(), `"balance_micro":5000000`) || !strings.Contains(wRed.Body.String(), `"aff_reward_micro":500000`) {
		t.Fatalf("PG redeem failed: %d %s", wRed.Code, wRed.Body.String())
	}
	if rBal1, bErr := rdb.Balance(ctx, rg1.CustomerID); bErr != nil || rBal1 != 700_000 { // 200_000 gift + 500_000 aff
		t.Fatalf("expected inviter Redis balance 700000 after redeem aff reward, got %d err=%v", rBal1, bErr)
	}

	// 9e. 单令牌独立限额 + 白名单 + Gemini 模型映射 + Embeddings + 渠道真实测试
	u2TokRes := httptest.NewRecorder()
	rNewTok := httptest.NewRequest(http.MethodPost, "/console/tokens", strings.NewReader(`{"name":"pg-capped","quota_limit_micro":20,"models":["gemini-alias","text-embedding-3-small"],"allow_ips":["10.88.0.0/24"]}`))
	rNewTok.AddCookie(u2Sess)
	handler.ServeHTTP(u2TokRes, rNewTok)
	if u2TokRes.Code != http.StatusCreated {
		t.Fatalf("PG create extended token failed: %d %s", u2TokRes.Code, u2TokRes.Body.String())
	}
	var createdTok struct {
		Token  struct{ ID int64 `json:"token_id"` } `json:"token"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(u2TokRes.Body.Bytes(), &createdTok)

	// GET /v1/models filtered by token whitelist
	rM := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rM.RemoteAddr = "127.0.0.1:1234"
	rM.Header.Set("X-Forwarded-For", "10.88.0.9")
	rM.Header.Set("Authorization", "Bearer "+createdTok.Secret)
	wM := httptest.NewRecorder()
	handler.ServeHTTP(wM, rM)
	if wM.Code != 200 || !strings.Contains(wM.Body.String(), "gemini-alias") || strings.Contains(wM.Body.String(), "gpt-live") {
		t.Fatalf("PG GET /v1/models whitelist mismatch: %d %s", wM.Code, wM.Body.String())
	}

	// Gemini native call (12*1 + 8*2 = 28 micro >= 20 token cap -> next call rejected with 402!)
	rGem := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-alias:generateContent?key="+createdTok.Secret, strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	rGem.RemoteAddr = "127.0.0.1:1234"
	rGem.Header.Set("X-Forwarded-For", "10.88.0.9")
	wGem := httptest.NewRecorder()
	handler.ServeHTTP(wGem, rGem)
	if wGem.Code != 200 || !strings.Contains(wGem.Body.String(), "gemini-pg-ok") {
		t.Fatalf("PG Gemini call failed: %d %s", wGem.Code, wGem.Body.String())
	}
	tokAfterUse, _ := pgStore.Tokens().GetByID(ctx, createdTok.Token.ID)
	if tokAfterUse.UsedMicro <= 0 {
		t.Fatalf("expected PG tokens.used_micro > 0 after call, got %d", tokAfterUse.UsedMicro)
	}

	// 2nd call hits token independent quota cap (402)
	rEmbOver := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"test"}`))
	rEmbOver.RemoteAddr = "127.0.0.1:1234"
	rEmbOver.Header.Set("X-Forwarded-For", "10.88.0.9")
	rEmbOver.Header.Set("Authorization", "Bearer "+createdTok.Secret)
	wEmbOver := httptest.NewRecorder()
	handler.ServeHTTP(wEmbOver, rEmbOver)
	if wEmbOver.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 on exhausted token quota against real PG/Redis, got %d %s", wEmbOver.Code, wEmbOver.Body.String())
	}

	// Unlimited token executes /v1/embeddings (200) verifying PG call_records protocol constraint
	_, secUnlim, err := admSvc.CreateTokenExtended(ctx, admin.CreateTokenInput{
		OwnerID: rg2.CustomerID, Name: "pg-unlim", GroupIDs: []int64{gPub.ID},
	}, admin.Actor{CustomerID: rg2.CustomerID, Role: customer.RoleCustomer})
	if err != nil {
		t.Fatal(err)
	}
	rEmbOK := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hello"}`))
	rEmbOK.Header.Set("Authorization", "Bearer "+secUnlim)
	wEmbOK := httptest.NewRecorder()
	handler.ServeHTTP(wEmbOK, rEmbOK)
	if wEmbOK.Code != 200 || !strings.Contains(wEmbOK.Body.String(), `"embedding"`) {
		t.Fatalf("PG /v1/embeddings call failed: %d %s", wEmbOK.Code, wEmbOK.Body.String())
	}

	// Channel real test endpoint
	rChTest := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/v1/channels/%d/test", chGem.ID), strings.NewReader(`{"model":"gemini-alias"}`))
	rChTest.AddCookie(admCookie)
	wChTest := httptest.NewRecorder()
	handler.ServeHTTP(wChTest, rChTest)
	if wChTest.Code != 200 || !strings.Contains(wChTest.Body.String(), `"ok":true`) || !strings.Contains(wChTest.Body.String(), `"gemini-live-real"`) {
		t.Fatalf("PG TestChannelModel failed: %d %s", wChTest.Code, wChTest.Body.String())
	}
}

