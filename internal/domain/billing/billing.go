package billing

import (
	"math"
	"math/big"

	"github.com/monikalnbo/relay-gateway/internal/domain/money"
)

const (
	tokensPerMillion = 1_000_000
	permilleBase     = 1_000
	// A1 保守图片预估（单图按 1600 输入 Token 计）
	DefaultImageInputTokens int64 = 1600
	// A1/A4 保守字节/Token 换算系数（中文/代码/推理场景宁高勿低）
	DefaultConservativeBytesPerToken int64 = 2
	// A1 未传 max_tokens 且分组未配置时的兜底输出上限
	DefaultMaxTokens int64 = 4096
)

// Rate 费率：每 100 万 Token 多少微元，整数。
type Rate struct {
	InputMicroPerMillion  int64
	OutputMicroPerMillion int64
}

// Usage Token 用量（整数）。
type Usage struct {
	InputTokens  int64
	OutputTokens int64
}

// EstimateInput 在途预估输入特征（A1：必须计入真实输入规模、图片数量与输出上限）。
type EstimateInput struct {
	InputBytes int64
	ImageCount int64
	MaxTokens  int64 // <= 0 表示客户端未传，须使用分组 DefaultMaxTokens
}

// Cost 使用精确整数运算计算费用，向上取整到微元，杜绝浮点与 int64 溢出。
// 公式：ceil((inTokens*inRate + outTokens*outRate) * ratioPermille / (1_000_000 * 1_000))
func Cost(u Usage, r Rate, ratioPermille int64) money.MicroYuan {
	if u.InputTokens < 0 {
		u.InputTokens = 0
	}
	if u.OutputTokens < 0 {
		u.OutputTokens = 0
	}
	if r.InputMicroPerMillion < 0 {
		r.InputMicroPerMillion = 0
	}
	if r.OutputMicroPerMillion < 0 {
		r.OutputMicroPerMillion = 0
	}
	if ratioPermille <= 0 {
		return 0
	}
	if (u.InputTokens == 0 || r.InputMicroPerMillion == 0) &&
		(u.OutputTokens == 0 || r.OutputMicroPerMillion == 0) {
		return 0
	}

	inTerm := new(big.Int).Mul(big.NewInt(u.InputTokens), big.NewInt(r.InputMicroPerMillion))
	outTerm := new(big.Int).Mul(big.NewInt(u.OutputTokens), big.NewInt(r.OutputMicroPerMillion))
	sum := new(big.Int).Add(inTerm, outTerm)
	num := new(big.Int).Mul(sum, big.NewInt(ratioPermille))
	denom := big.NewInt(tokensPerMillion * permilleBase)

	// 向上取整：ceil(num / denom) = (num + denom - 1) / denom
	num.Add(num, new(big.Int).Sub(denom, big.NewInt(1)))
	q := new(big.Int).Quo(num, denom)
	if !q.IsInt64() {
		return money.MicroYuan(math.MaxInt64)
	}
	return money.MicroYuan(q.Int64())
}

// Estimate A1 并发在途预估：计入真实输入字节数、图片数与 max_tokens（缺失按分组默认上限）。
func Estimate(in EstimateInput, r Rate, ratioPermille int64, groupDefaultMaxTokens int) money.MicroYuan {
	inputTokens := ceilDiv(maxInt64(in.InputBytes, 0), DefaultConservativeBytesPerToken)
	if in.ImageCount > 0 {
		inputTokens += in.ImageCount * DefaultImageInputTokens
	}
	// 最少按 1 输入 Token 预估
	if inputTokens < 1 {
		inputTokens = 1
	}

	maxOut := in.MaxTokens
	if maxOut <= 0 {
		if groupDefaultMaxTokens > 0 {
			maxOut = int64(groupDefaultMaxTokens)
		} else {
			maxOut = DefaultMaxTokens
		}
	}

	return Cost(Usage{
		InputTokens:  inputTokens,
		OutputTokens: maxOut,
	}, r, ratioPermille)
}

// DisconnectEstimate A4 流式断连拿不到上游 usage 时的保守估算兜底。
// bytesPerToken <= 0 时取 DefaultConservativeBytesPerToken (2)，宁高勿低。
func DisconnectEstimate(inputBytes int64, imageCount int64, outputBytes int64, r Rate, ratioPermille int64, bytesPerToken int64) (Usage, money.MicroYuan) {
	if bytesPerToken <= 0 {
		bytesPerToken = DefaultConservativeBytesPerToken
	}
	inTokens := ceilDiv(maxInt64(inputBytes, 0), bytesPerToken)
	if imageCount > 0 {
		inTokens += imageCount * DefaultImageInputTokens
	}
	outTokens := ceilDiv(maxInt64(outputBytes, 0), bytesPerToken)
	u := Usage{InputTokens: inTokens, OutputTokens: outTokens}
	return u, Cost(u, r, ratioPermille)
}

func ceilDiv(a, b int64) int64 {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
