package client

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
)

func TestValidateChainlinkRound(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	tests := []struct {
		name            string
		answer          *big.Int
		updatedAt       *big.Int
		roundID         *big.Int
		answeredInRound *big.Int
		wantErr         bool
	}{
		{
			name:            "valid",
			answer:          big.NewInt(2000_00000000),
			updatedAt:       big.NewInt(now.Add(-5 * time.Minute).Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
		},
		{
			name:            "non-positive answer",
			answer:          big.NewInt(0),
			updatedAt:       big.NewInt(now.Add(-5 * time.Minute).Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
			wantErr:         true,
		},
		{
			name:            "stale",
			answer:          big.NewInt(2000_00000000),
			updatedAt:       big.NewInt(now.Add(-2 * time.Hour).Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
			wantErr:         true,
		},
		{
			name:            "answered in old round",
			answer:          big.NewInt(2000_00000000),
			updatedAt:       big.NewInt(now.Add(-5 * time.Minute).Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(9),
			wantErr:         true,
		},
		{
			name:            "future timestamp",
			answer:          big.NewInt(2000_00000000),
			updatedAt:       big.NewInt(now.Add(time.Second).Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
			wantErr:         true,
		},
		{
			name:            "nil answer",
			updatedAt:       big.NewInt(now.Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
			wantErr:         true,
		},
		{
			name:            "nil updatedAt",
			answer:          big.NewInt(2000_00000000),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
			wantErr:         true,
		},
		{
			name:            "nil round ID",
			answer:          big.NewInt(2000_00000000),
			updatedAt:       big.NewInt(now.Unix()),
			answeredInRound: big.NewInt(10),
			wantErr:         true,
		},
		{
			name:      "nil answered in round",
			answer:    big.NewInt(2000_00000000),
			updatedAt: big.NewInt(now.Unix()),
			roundID:   big.NewInt(10),
			wantErr:   true,
		},
		{
			name:            "at staleness boundary",
			answer:          big.NewInt(2000_00000000),
			updatedAt:       big.NewInt(now.Add(-time.Hour).Unix()),
			roundID:         big.NewInt(10),
			answeredInRound: big.NewInt(10),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateChainlinkRound(tt.answer, tt.updatedAt, tt.roundID, tt.answeredInRound, time.Hour, now)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateChainlinkRound() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestChainlinkAnswerToFloat(t *testing.T) {
	price := chainlinkAnswerToFloat(big.NewInt(123456789000), 8)
	got, _ := price.Float64()
	if got != 1234.56789 {
		t.Fatalf("chainlinkAnswerToFloat() = %v, want 1234.56789", got)
	}
}

// stubChainlinkCaller answers latestRoundData and decimals for the feeds in answers,
// and fails every call to a feed in broken.
type stubChainlinkCaller struct {
	answers map[common.Address]int64
	broken  map[common.Address]bool
}

func (s *stubChainlinkCaller) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return []byte{1}, nil
}

func (s *stubChainlinkCaller) CallContract(_ context.Context, call ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	feed := *call.To
	if s.broken[feed] {
		return nil, errors.New("execution reverted")
	}
	method, err := parsedChainlinkAggregatorABI.MethodById(call.Data)
	if err != nil {
		return nil, err
	}
	if method.Name == "decimals" {
		return method.Outputs.Pack(uint8(8))
	}
	now := big.NewInt(time.Now().Unix())
	return method.Outputs.Pack(big.NewInt(1), big.NewInt(s.answers[feed]), now, now, big.NewInt(1))
}

// One unreadable token feed used to fail the whole batch, taking the healthy tokens
// down with it.
func TestChainlinkBatchSkipsUnreadableTokenFeed(t *testing.T) {
	ethFeed := common.HexToAddress("0x1")
	goodFeed := common.HexToAddress("0x2")
	badFeed := common.HexToAddress("0x3")
	caller := &stubChainlinkCaller{
		answers: map[common.Address]int64{ethFeed: 300000000000, goodFeed: 100000000},
		broken:  map[common.Address]bool{badFeed: true},
	}
	feed, err := NewChainlinkPriceFeedWithCaller(map[uint16]string{1: goodFeed.Hex(), 2: badFeed.Hex()}, caller, ethFeed, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	prices, err := feed.GetBatchTokenPrices(context.Background(), []uint16{1, 2})
	if err != nil {
		t.Fatalf("GetBatchTokenPrices() failed: %v", err)
	}
	if len(prices) != 1 {
		t.Fatalf("GetBatchTokenPrices() returned %d prices, want 1: %v", len(prices), prices)
	}
	// Without ETH/USD no ratio can be computed, so that failure still fails the batch.
	caller.broken[ethFeed] = true
	if _, err := feed.GetBatchTokenPrices(context.Background(), []uint16{1, 2}); err == nil {
		t.Fatal("GetBatchTokenPrices() succeeded without an ETH price, want error")
	}
}
