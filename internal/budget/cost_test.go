package budget

import (
	"math"
	"testing"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
)

func TestCost(t *testing.T) {
	tests := []struct {
		name               string
		price              config.Price
		prompt, completion int
		want               int64
	}{
		{"zero tokens", config.Price{Input: 3_000_000, Output: 15_000_000}, 0, 0, 0},
		{"zero prices", config.Price{}, 1000, 1000, 0},
		{"exact million tokens", config.Price{Input: 3_000_000, Output: 15_000_000}, 1_000_000, 1_000_000, 18_000_000},
		{"one token at 3 USD/1M rounds up to 3 micro", config.Price{Input: 3_000_000}, 1, 0, 3},
		{"tiny price rounds up to 1 micro", config.Price{Input: 1}, 1, 0, 1},
		{"each side rounds up separately", config.Price{Input: 1, Output: 1}, 1, 1, 2},
		{"exact division does not round", config.Price{Input: 1_000_000}, 7, 0, 7},
		{"just over rounds up", config.Price{Input: 500_001}, 2, 0, 2},
		{"negative tokens count as zero", config.Price{Input: 5, Output: 5}, -4, -4, 0},
		{"large but exact", config.Price{Input: 1_000_000_000_000, Output: 0}, 10_000_000, 0, 10_000_000_000_000},
		{"product overflows int64 before division", config.Price{Input: 1_000_000_000_000}, 1 << 40, 0, 1 << 40 * 1_000_000},
		{"quotient overflows: saturates", config.Price{Input: 1_000_000_000_000}, math.MaxInt, 0, math.MaxInt64},
		{"sum saturates", config.Price{Input: 1_000_000_000_000, Output: 1_000_000_000_000}, 5_000_000_000_000_000, 5_000_000_000_000_000, math.MaxInt64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Cost(tt.price, tt.prompt, tt.completion); got != tt.want {
				t.Fatalf("Cost = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestEstimateUsesMostExpensiveTarget(t *testing.T) {
	cheap := config.Price{Input: 1_000_000, Output: 1_000_000}
	dear := config.Price{Input: 2_000_000, Output: 10_000_000}
	// 1000 prompt + 4096 completion.
	if got, want := Estimate([]config.Price{cheap, dear}, 1000, 4096), Cost(dear, 1000, 4096); got != want {
		t.Fatalf("estimate = %d, want %d", got, want)
	}
	if got, want := Estimate([]config.Price{dear, cheap}, 1000, 4096), Cost(dear, 1000, 4096); got != want {
		t.Fatalf("order must not matter: %d, want %d", got, want)
	}
	// Cheaper per output token but pricier per input token wins when the prompt dominates.
	inputHeavy := config.Price{Input: 10_000_000, Output: 1}
	if got, want := Estimate([]config.Price{dear, inputHeavy}, 1_000_000, 1), Cost(inputHeavy, 1_000_000, 1); got != want {
		t.Fatalf("estimate = %d, want %d", got, want)
	}
	if Estimate(nil, 10, 10) != 0 {
		t.Fatal("no targets must estimate 0")
	}
}

func TestFormatUSD(t *testing.T) {
	tests := map[int64]string{0: "0.000000", 1: "0.000001", 1_500_000: "1.500000", 123_456_789: "123.456789", -250_000: "-0.250000", math.MinInt64: "-9223372036854.775808"}
	for in, want := range tests {
		if got := FormatUSD(in); got != want {
			t.Errorf("FormatUSD(%d) = %q, want %q", in, got, want)
		}
	}
}
