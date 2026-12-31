package token

// 下游令牌：每客户每用途一个 key，勾选分组。库里只存哈希+前缀，明文只在创建时显示一次。
type Token struct {
	ID              int64
	CustomerID      int64
	Prefix          string // 前缀索引定位
	Hash            string
	GroupIDs        []int64
	ConcurrencyMax  int
	ArrearsLimitMicro int64
	Revoked         bool
}
