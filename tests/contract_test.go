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
