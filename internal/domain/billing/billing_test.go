package billing

import (
	"testing"

	"github.com/monikalnbo/relay-gateway/internal/domain/money"
)

func TestCostCeilingAndNoOverflow(t *testing.T) {
	r := Rate{InputMicroPerMillion: 3_000_000, OutputMicroPerMillion: 15_000_000}
	// 1 input token at 3_000_000 micro/M * 1.0x = 3 micro
	if got := Cost(Usage{InputTokens: 1}, r, 1000); got != 3 {
		t.Fatalf("expected 3, got %d", got)
	}
	// Fractional micro MUST round UP (ceiling)
	if got := Cost(Usage{InputTokens: 1}, Rate{InputMicroPerMillion: 1}, 1000); got != 1 {
		t.Fatalf("expected ceil 1 micro, got %d", got)
	}
	// Ratio 1200 permille (1.2x)
	if got := Cost(Usage{InputTokens: 1000, OutputTokens: 200}, r, 1200); got != 7200 {
		t.Fatalf("expected 7200, got %d", got)
	}
	// Zero float money formatting
	if got := money.MicroYuan(100_000).FormatYuan(); got != "0.100000" {
		t.Fatalf("expected 0.100000, got %s", got)
	}
	if got := money.MicroYuan(-1234).FormatYuan(); got != "-0.001234" {
		t.Fatalf("expected -0.001234, got %s", got)
	}
	parsed, err := money.ParseYuan("12.345")
	if err != nil || parsed != 12_345_000 {
		t.Fatalf("ParseYuan failed: %v %d", err, parsed)
	}
}
