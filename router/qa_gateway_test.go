package router

import (
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"strings"
	"testing"
)

func (h *relayHarness) qaSend(t *testing.T, path, contentType, body, callID string) relayOutcome {
	t.Helper()
	var before model.Token
	require.NoError(t, model.DB.First(&before, h.tokenID).Error)
	var lastLog int
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Select("COALESCE(MAX(id), 0)").Scan(&lastLog).Error)

	request, err := http.NewRequest(http.MethodPost, h.gateway.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+relayTestToken)
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("X-Client-Trace", "trace-1")
	if callID != "" {
		request.Header.Set("x-litellm-call-id", callID)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	received, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	h.waitIdle(t)

	outcome := relayOutcome{status: response.StatusCode, header: response.Header, body: string(received)}
	var after model.Token
	require.NoError(t, model.DB.First(&after, h.tokenID).Error)
	outcome.quota = before.RemainQuota - after.RemainQuota
	_ = model.LOG_DB.Where("id > ? AND type = ?", lastLog, model.LogTypeConsume).Order("id DESC").First(&outcome.log).Error
	return outcome
}
func TestQAGateway(t *testing.T) {
	h := newRelayHarness(t)
	for _, rate := range []float64{0.5, 1.0} {
		ch := h.newChannel(constant.ChannelTypeAdvancedCustom, "fake")
		ch.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{
			{IncomingPath: "/v1/chat/completions", UpstreamPath: "/openai/chat/completions"},
			{IncomingPath: "/v1/responses", UpstreamPath: "/openai/chat/completions", Converter: "openai_responses_to_openai_chat_completions"},
		}}})
		ch.CostRatio = &rate
		h.install(t, ch)
		for path, body := range map[string]string{"/v1/chat/completions": relayTestBody, "/v1/responses": `{"model":"` + relayTestModel + `","input":"hello there"}`} {
			first := -1
			for _, id := range []string{"", "qa-same", "qa-same"} {
				h.upstream.reset()
				o := h.qaSend(t, path, "application/json", body, id)
				require.Equal(t, 200, o.status, o.body)
				req := h.upstream.captured()
				require.Len(t, req, 1)
				require.Contains(t, req[0].Body, "messages")
				require.Equal(t, ch.Id, o.log.ChannelId)
				require.Positive(t, o.quota)
				require.Equal(t, o.quota, o.log.Quota)
				if first < 0 {
					first = o.quota
				}
				require.Equal(t, first, o.quota)
				t.Log(path, id, ch.Id, o.quota)
				require.NotNil(t, o.log.StandardQuota)
				require.NotNil(t, o.log.CostQuota)
				t.Log("list,cost", *o.log.StandardQuota, *o.log.CostQuota)
				require.InDelta(t, float64(*o.log.StandardQuota)*rate, *o.log.CostQuota, 0.51)
			}
		}
	}
}
