package group

import "time"

// ModelRate 分组下某个模型的整数微元费率（每 1,000,000 Token）。
type ModelRate struct {
	ModelID               string `json:"model_id"`
	InputMicroPerMillion  int64  `json:"input_micro_per_million"`
	OutputMicroPerMillion int64  `json:"output_micro_per_million"`
}

// Group 分组：决定可用模型与费率、上游渠道池、价格倍率、并发与欠费上限。
type Group struct {
	ID                 int64
	Name               string
	Description        string
	IsPublic           bool // 是否在公开模型价格目录与自助注册候选可见
	Models             []ModelRate
	ChannelIDs         []int64
	PriceRatioPermille int64 // 价格倍率千分比，整数运算（1000 = 1.0x）
	ConcurrencyMax     int
	ArrearsLimitMicro  int64
	DefaultMaxTokens   int // A1: 未传 max_tokens 时按此默认上限做在途预估
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// FindModelRate 查找模型费率。
func (g Group) FindModelRate(modelID string) (ModelRate, bool) {
	for _, m := range g.Models {
		if m.ModelID == modelID {
			return m, true
		}
	}
	return ModelRate{}, false
}
