package tests

import "testing"

// 跨层端到端契约/越权测试骨架。单元测试跟模块放 *_test.go，跨层放这里。
// 全部 t.Skip 明示未实现，不假绿；业务落地时逐个去掉 Skip 补真断言。
// 一条命令回归：go test ./...

func TestUnauthenticatedAccessRejected(t *testing.T) {
	t.Skip("TODO: 未登录访问协议/控制台入口应默认拒绝，待 httpapi 鉴权落地")
}

func TestCrossCustomerAccessRejected(t *testing.T) {
	t.Skip("TODO: 跨客户查账单/余额/key 应被归属校验拒绝，待 console 落地")
}

func TestCustomerCannotCallAdminAPI(t *testing.T) {
	t.Skip("TODO: 普通客户打管理员接口应拒绝，待 admin/console 分离落地")
}

func TestSettlementIdempotent(t *testing.T) {
	t.Skip("TODO: 同 request_id 重复结算不重复扣费，待 settlement 落地")
}

func TestInsufficientBalanceEnvelope(t *testing.T) {
	t.Skip("TODO: 402 按 anthropic/openai 官方信封返回，待 httpapi 落地并 SDK 实测")
}

func TestStaticRouteDoesNotSwallowAPI(t *testing.T) {
	t.Skip("TODO: 静态通配路由不得吞 API 的 404/未授权，待 httpapi 路由分组落地")
}

// 边缘漏洞清单占位用例（docs/vulnerability-checklist.md），落地逐个去 Skip。

func TestRevokedKeyRejectedImmediately(t *testing.T) {
	t.Skip("TODO C1: 吊销 key/冻结客户瞬间打请求必须立刻 401/403，无 Redis 缓存窗口，待 admin+redis 同步失效落地")
}

func TestForgedXForwardedForIgnored(t *testing.T) {
	t.Skip("TODO C3: 非可信来源伪造 X-Forwarded-For 时记录 IP 必须是真实对端 IP，待 httpapi 取 IP 与 config CIDR 校验落地")
}

func TestCrossCustomerBillAccessRejected(t *testing.T) {
	t.Skip("TODO B1/越权: 跨客户查账单必须拒绝且不泄露存在性，待 console 归属校验落地")
}

func TestCrossCustomerPreviousResponseIDRejected(t *testing.T) {
	t.Skip("TODO B1: 跨客户传 previous_response_id 必须拒绝且不泄露存在性，须校验 customer_id+group_id，待 gateway 路由映射落地")
}

func TestUpstreamErrorBodySanitized(t *testing.T) {
	t.Skip("TODO B3: 上游错误体含敏感域名/key 前缀时下游报错必须已脱敏、按官方信封重写，待 httpapi/upstream 落地")
}

func TestConcurrentEstimateCannotBreachArrearsLimit(t *testing.T) {
	t.Skip("TODO A1: 并发在途预估（含超大上下文/多图/未传 max_tokens）不得击穿分组欠费上限，待 billing 预估+Redis 准入落地")
}

func TestPGSuccessRedisFailureClosesAdmissionWindow(t *testing.T) {
	t.Skip("TODO A2: PG 落账成功但 Redis 扣减失败时须暂停该客户准入，不得在窗口期继续放行，待 settlement/worker 落地")
}

func TestFirstByteExcludesControlFrames(t *testing.T) {
	t.Skip("TODO B2: keep-alive/message_start/空 chunk 不算首字节不误扣，工具调用 delta 算首字节，待 protocol 事件分类落地")
}

func TestWebSymlinkTraversalRejected(t *testing.T) {
	t.Skip("TODO C4: web/ 内 symlink 指向根外文件必须 404 且禁目录浏览，待 httpapi 静态服务落地")
}

func TestUpstreamBaseURLSSRFRejected(t *testing.T) {
	t.Skip("TODO C5: 管理端上游 Base URL 指向回环/内网必须拒绝，防 SSRF 与 DNS 重绑定，待 admin/upstream 校验落地")
}

func TestPendingSettlementQueueSurvivesRestart(t *testing.T) {
	t.Skip("TODO A3: 待结算队列须挂 Docker 卷+fsync，重启回放不丢账，待 worker 落地")
}

func TestDisconnectEstimateUsesConservativeCoefficient(t *testing.T) {
	t.Skip("TODO A4: 断连估算系数保守上限、账单标记、频繁断连风控，待 billing 落地")
}

func TestMasterKeyRotationDualDecrypt(t *testing.T) {
	t.Skip("TODO C2: Master Key 轮换带 key_version 新旧双解、全部重加密后切主版本，待 crypto 落地")
}

func TestMonthlyPartitionPrecreated(t *testing.T) {
	t.Skip("TODO D1: DEFAULT 分区兜底+提前建下 2 个月分区，跨月写入不断档，待 worker/postgres 落地")
}

func TestStreamIdleTimeoutSeparateFromConnect(t *testing.T) {
	t.Skip("TODO D2: 连接超时与流式空闲超时分开，长吐字不误掐、僵死连接释放并发槽，待 upstream 落地")
}

func TestUpstream429DoesNotTripCircuitBreaker(t *testing.T) {
	t.Skip("TODO D3: 上游瞬时 429 只退避不熔断主力渠道，待 worker/upstream 落地")
}
