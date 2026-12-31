package billing

import "github.com/monikalnbo/relay-gateway/internal/domain/money"

// Rate 费率：每 100 万 Token 多少微元，整数。
type Rate struct {
	InputMicroPerMillion  int64
	OutputMicroPerMillion int64
}

type Usage struct {
	InputTokens  int64
	OutputTokens int64
}

// Cost 向上取整到微元。TODO: 实现整数计价与倍率。
func Cost(u Usage, r Rate, ratioPermille int64) money.MicroYuan {
	_ = u; _ = r; _ = ratioPermille
	return 0 // 未实现
}
