package money

// MicroYuan 整数微元。1 元 = 1_000_000 微元。全程 int64，禁止 float。
type MicroYuan int64

const (
	MicroPerYuan   MicroYuan = 1_000_000
	SignupGift     MicroYuan = 100_000 // 初始赠送 0.1 元
)

func (m MicroYuan) Add(o MicroYuan) MicroYuan { return m + o }
func (m MicroYuan) Sub(o MicroYuan) MicroYuan { return m - o }
func (m MicroYuan) Negative() bool             { return m < 0 }
