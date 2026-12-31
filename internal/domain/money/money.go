package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MicroYuan 整数微元。1 元 = 1_000_000 微元。全程 int64，禁止 float。
type MicroYuan int64

const (
	MicroPerYuan MicroYuan = 1_000_000
	SignupGift   MicroYuan = 100_000 // 初始赠送 0.1 元
)

func (m MicroYuan) Add(o MicroYuan) MicroYuan { return m + o }
func (m MicroYuan) Sub(o MicroYuan) MicroYuan { return m - o }
func (m MicroYuan) Negative() bool            { return m < 0 }
func (m MicroYuan) Int64() int64              { return int64(m) }

// FormatYuan 用纯整数运算将微元格式化为固定 6 位小数的元字符串（例如 100000 -> "0.100000"）。
func (m MicroYuan) FormatYuan() string {
	v := int64(m)
	neg := v < 0
	var abs uint64
	if neg {
		// 避免 math.MinInt64 取反溢出
		abs = uint64(-(v + 1)) + 1
	} else {
		abs = uint64(v)
	}
	whole := abs / uint64(MicroPerYuan)
	frac := abs % uint64(MicroPerYuan)
	if neg {
		return fmt.Sprintf("-%d.%06d", whole, frac)
	}
	return fmt.Sprintf("%d.%06d", whole, frac)
}

// ParseYuan 纯整数解析十进制元字符串（最多 6 位小数）为微元，禁止 float64。
func ParseYuan(s string) (MicroYuan, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("money: empty amount")
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, errors.New("money: invalid decimal format")
	}
	wholeStr := parts[0]
	if wholeStr == "" {
		wholeStr = "0"
	}
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil || whole < 0 {
		return 0, errors.New("money: invalid integer part")
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) > 6 {
			return 0, errors.New("money: too many decimal places (max 6)")
		}
		f += strings.Repeat("0", 6-len(f))
		frac, err = strconv.ParseInt(f, 10, 64)
		if err != nil || frac < 0 {
			return 0, errors.New("money: invalid fractional part")
		}
	}
	total := whole*int64(MicroPerYuan) + frac
	if whole > (1<<62)/int64(MicroPerYuan) {
		return 0, errors.New("money: amount overflow")
	}
	if neg {
		total = -total
	}
	return MicroYuan(total), nil
}
