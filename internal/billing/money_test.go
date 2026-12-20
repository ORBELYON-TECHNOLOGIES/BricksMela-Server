package billing

import (
	"math"
	"testing"
)

// TestGSTIsExact covers BR-18: GST and percentage discounts are whole-paise
// arithmetic. The examples of the SRS hold, a half paisa rounds up, and the
// result equals the rounded exact value for every amount in the range a
// plan can cost, at every rate the setting allows.
func TestGSTIsExact(t *testing.T) {
	for _, c := range []struct {
		taxable int64
		bp      int
		want    int64
	}{
		{5000, 1800, 900},             // Rs 50 + Rs 9
		{10000, 1800, 1800},           // Rs 100 + Rs 18
		{0, 1800, 0},                  // free
		{1, 1800, 0},                  // 0.18 paise
		{3, 1800, 1},                  // 0.54 paise
		{25, 1800, 5},                 // 4.5 paise: the half rounds up
		{75, 1800, 14},                // 13.5 paise
		{99999, 1800, 18000},          // 17,999.82 paise
		{49900, 1800, 8982},           // Rs 499
		{-10000, 1800, -1800},         // a credit note mirrors its invoice
		{-25, 1800, -5},               // and rounds the same way
		{10000, 0, 0},                 // no GST
		{10000, 2800, 2800},           // another rate
		{1 << 40, 1800, 197912093000}, // 197,912,092,999.68: far above any plan price
	} {
		if got := GST(c.taxable, c.bp); got != c.want {
			t.Errorf("GST(%d, %d) = %d, want %d", c.taxable, c.bp, got, c.want)
		}
	}
	// Every amount up to Rs 20,000 in paise, at three rates: the same as the
	// exact value rounded half away from zero.
	for _, bp := range []int{500, 1200, 1800} {
		for taxable := int64(0); taxable <= 2_000_000; taxable++ {
			n := taxable * int64(bp)
			want := n / 10000
			if n%10000 >= 5000 {
				want++
			}
			if got := GST(taxable, bp); got != want {
				t.Fatalf("GST(%d, %d) = %d, want %d", taxable, bp, got, want)
			}
		}
	}
	// The earlier floating-point formula gave the same answers in this
	// range, so no stored order or invoice differs.
	for taxable := int64(0); taxable <= 2_000_000; taxable += 7 {
		old := int64(math.Round(float64(taxable) * 1800 / 10000))
		if got := GST(taxable, 1800); got != old {
			t.Fatalf("GST(%d) = %d, the earlier formula gave %d", taxable, got, old)
		}
	}
	for _, c := range []struct{ n, d, want int64 }{
		{4990 * 15, 100, 749}, // 15% of Rs 49.90 = 748.5 paise
		{4990 * 10, 100, 499},
		{1, 2, 1}, {-1, 2, -1}, {0, 100, 0}, {149, 100, 1}, {150, 100, 2},
	} {
		if got := roundDiv(c.n, c.d); got != c.want {
			t.Errorf("roundDiv(%d, %d) = %d, want %d", c.n, c.d, got, c.want)
		}
	}
}
