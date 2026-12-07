package openai

import (
	"errors"
	"math"
	"net/http/httptest"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type realtimeReserveStub struct {
	relaycommon.BillingSettler
	targets []int
}

func (s *realtimeReserveStub) Reserve(target int) error {
	s.targets = append(s.targets, target)
	if target > 100 {
		return errors.New("insufficient quota")
	}
	return nil
}

// The plugin reports each response. The session reserves against the running
// total and must settle all observed usage when the last reservation is denied.
func TestRealtimeResponseCostsAndClosingUsage(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
	billing := &realtimeReserveStub{}
	info := &relaycommon.RelayInfo{
		Billing: billing, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"},
		PriceData: types.PriceData{ModelRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
	}
	var total dto.RealtimeUsage
	var previousCost int
	observe := func(n int) (int, error) {
		usage := dto.RealtimeUsage{TotalTokens: n, InputTokens: n, InputTokenDetails: dto.InputTokenDetails{TextTokens: n}}
		return preConsumeUsage(ctx, info, &usage, &total, &previousCost)
	}
	for _, tokens := range []int{40, 30} {
		cost, err := observe(tokens)
		require.NoError(t, err)
		require.Equal(t, tokens, cost)
	}
	_, err := observe(60)
	require.Error(t, err)
	require.Equal(t, []int{40, 70, 130}, billing.targets)
	require.Equal(t, 130, total.TotalTokens)
	require.Equal(t, 130, total.InputTokenDetails.TextTokens)
	_, err = observe(math.MaxInt)
	require.Error(t, err)
	require.Equal(t, math.MaxInt, total.TotalTokens)
	require.Equal(t, math.MaxInt, total.InputTokenDetails.TextTokens)
}
