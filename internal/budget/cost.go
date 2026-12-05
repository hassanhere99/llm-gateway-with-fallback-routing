package budget

import (
	"math"
	"math/bits"
	"strconv"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/config"
)

// DefaultMaxCompletionTokens is assumed when a request sets neither max_completion_tokens
// nor max_tokens.
const DefaultMaxCompletionTokens = 4096

const perMillion = 1_000_000

// Cost returns the micro-USD cost of a call: ceil(prompt*in/1e6) + ceil(completion*out/1e6).
// Each side rounds up so a stream of tiny requests can never be free. It saturates at
// math.MaxInt64 instead of overflowing.
func Cost(p config.Price, promptTokens, completionTokens int) int64 {
	a, b := perMillionCeil(promptTokens, p.Input), perMillionCeil(completionTokens, p.Output)
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// perMillionCeil computes ceil(tokens*price/1e6) from the full 128-bit product, so the
// multiplication cannot wrap before the division.
func perMillionCeil(tokens int, price int64) int64 {
	if tokens <= 0 || price <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(tokens), uint64(price))
	if hi >= perMillion { // Div64 would panic: the quotient does not fit in 64 bits
		return math.MaxInt64
	}
	q, r := bits.Div64(hi, lo, perMillion)
	if q >= math.MaxInt64 {
		return math.MaxInt64
	}
	if r != 0 {
		q++
	}
	return int64(q)
}

// Estimate is the amount to reserve before a request runs. We do not know which target
// of the alias will answer (failover decides later), so it reserves the cost at the most
// expensive target: over-reserving is released at settlement, under-reserving would let
// a team overshoot its budget.
func Estimate(prices []config.Price, promptTokens, maxCompletionTokens int) int64 {
	var most int64
	for _, p := range prices {
		most = max(most, Cost(p, promptTokens, maxCompletionTokens))
	}
	return most
}

// FormatUSD renders micro-USD as a decimal dollar amount with 6 fractional digits.
func FormatUSD(micro int64) string {
	sign := ""
	u := uint64(micro)
	if micro < 0 {
		sign, u = "-", -u
	}
	frac := strconv.FormatUint(u%perMillion, 10)
	for len(frac) < 6 {
		frac = "0" + frac
	}
	return sign + strconv.FormatUint(u/perMillion, 10) + "." + frac
}
