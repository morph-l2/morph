package updater

import (
	"math/big"
	"testing"

	"morph-l2/token-price-oracle/client"
)

// 18-decimals used to be computed in uint8, so a token with more than 18 decimals got
// an exponent 256 too large instead of a negative one.
func TestCalculatePriceRatioDecimals(t *testing.T) {
	pow10 := func(n int64) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(n), nil) }
	price := &client.TokenPrice{TokenPriceUSD: big.NewFloat(2), EthPriceUSD: big.NewFloat(4000)}

	// ratio = scale * (2/4000) * 10^(18-decimals)
	for _, tt := range []struct {
		decimals uint8
		scale    *big.Int
		want     *big.Int
	}{
		{decimals: 6, scale: pow10(6), want: new(big.Int).Mul(pow10(14), big.NewInt(5))},
		{decimals: 18, scale: pow10(18), want: new(big.Int).Mul(pow10(14), big.NewInt(5))},
		{decimals: 20, scale: pow10(20), want: new(big.Int).Mul(pow10(14), big.NewInt(5))},
		{decimals: 24, scale: pow10(18), want: new(big.Int).Mul(pow10(8), big.NewInt(5))},
	} {
		got, err := (&PriceUpdater{}).calculatePriceRatioWithInfo(1, price, &TokenInfo{Decimals: tt.decimals, Scale: tt.scale})
		if err != nil {
			t.Fatalf("decimals=%d: %v", tt.decimals, err)
		}
		if got.Cmp(tt.want) != 0 {
			t.Fatalf("decimals=%d: ratio = %s, want %s", tt.decimals, got, tt.want)
		}
	}
}
