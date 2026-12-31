package group

// 分组：决定可用模型、上游渠道池、价格倍率、并发与欠费上限。
type Group struct {
	ID                int64
	Name              string
	ModelIDs          []string
	ChannelIDs        []int64
	PriceRatioPermille int64 // 价格倍率千分比，整数运算
	ConcurrencyMax    int
	ArrearsLimitMicro int64
}
