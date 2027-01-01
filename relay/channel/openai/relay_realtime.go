package openai

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func OpenaiRealtimeHandler(c *gin.Context, info *relaycommon.RelayInfo) (*types.NewAPIError, *dto.RealtimeUsage) {
	if info == nil || info.ClientWs == nil || info.TargetWs == nil {
		return types.NewError(fmt.Errorf("invalid websocket connection"), types.ErrorCodeBadResponse), nil
	}

	info.IsStream = true
	clientConn := info.ClientWs
	targetConn := info.TargetWs

	clientClosed := make(chan struct{})
	targetClosed := make(chan struct{})
	sendChan := make(chan []byte, 100)
	receiveChan := make(chan []byte, 100)
	errChan := make(chan error, 2)

	var usageMu sync.Mutex
	var localUsage, totalUsage dto.RealtimeUsage
	var previousCost int
	var pending *dto.RealtimeUsage
	usageClosed := false

	// Both readers use and update the session's tools, audio formats and token estimates.
	accountEvent := func(event *dto.RealtimeEvent, fromClient bool) (int, error) {
		usageMu.Lock()
		defer usageMu.Unlock()
		if usageClosed {
			return 0, context.Canceled
		}
		if s := event.Session; s != nil {
			switch {
			case fromClient && event.Type == dto.RealtimeEventTypeSessionUpdate && s.Tools != nil:
				info.RealtimeTools = s.Tools
			case !fromClient && (event.Type == dto.RealtimeEventTypeSessionUpdated || event.Type == dto.RealtimeEventTypeSessionCreated):
				info.InputAudioFormat = common.GetStringIfEmpty(s.InputAudioFormat, info.InputAudioFormat)
				info.OutputAudioFormat = common.GetStringIfEmpty(s.OutputAudioFormat, info.OutputAudioFormat)
				return 0, nil
			}
		}

		done := !fromClient && event.Type == dto.RealtimeEventTypeResponseDone
		observed := &localUsage
		if done && event.Response != nil && event.Response.Usage != nil {
			// Upstream's final response usage replaces this response's estimates.
			observed = event.Response.Usage
		} else {
			text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
			if err != nil {
				return 0, fmt.Errorf("error counting text token: %w", err)
			}
			logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", event.Type, text, audio))
			tokens := addRealtimeTokens(max(text, 0), audio)
			localUsage.TotalTokens = addRealtimeTokens(localUsage.TotalTokens, tokens)
			if fromClient || done {
				localUsage.InputTokens = addRealtimeTokens(localUsage.InputTokens, tokens)
				localUsage.InputTokenDetails.TextTokens = addRealtimeTokens(localUsage.InputTokenDetails.TextTokens, text)
				localUsage.InputTokenDetails.AudioTokens = addRealtimeTokens(localUsage.InputTokenDetails.AudioTokens, audio)
			} else {
				localUsage.OutputTokens = addRealtimeTokens(localUsage.OutputTokens, tokens)
				localUsage.OutputTokenDetails.TextTokens = addRealtimeTokens(localUsage.OutputTokenDetails.TextTokens, text)
				localUsage.OutputTokenDetails.AudioTokens = addRealtimeTokens(localUsage.OutputTokenDetails.AudioTokens, audio)
			}
			if !done {
				return 0, nil
			}
			info.IsFirstRequest = false
		}

		cost, err := preConsumeUsage(c, info, observed, &totalUsage, &previousCost)
		if err != nil && !info.RealtimeCommitUnknown && !service.CumulativeRealtimeUsage(info) {
			copyUsage := *observed
			pending = &copyUsage
		}
		localUsage = dto.RealtimeUsage{}
		return cost, err
	}

	// The request plugins answer the client and cancel upstream responses
	// from either reader, so each socket takes one writer at a time.
	var clientWriteMu, targetWriteMu sync.Mutex
	writeClient := func(message []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return helper.WssString(c, clientConn, string(message))
	}
	writeTarget := func(message []byte) error {
		targetWriteMu.Lock()
		defer targetWriteMu.Unlock()
		return helper.WssString(c, targetConn, string(message))
	}
	plugins := requestplugin.NewRealtime(c, info, func(message []byte) {
		if err := writeClient(message); err != nil {
			select {
			case errChan <- fmt.Errorf("error writing to client: %v", err):
			default:
			}
		}
	}, func(message []byte) {
		if err := writeTarget(message); err != nil {
			select {
			case errChan <- fmt.Errorf("error writing to target: %v", err):
			default:
			}
		}
	})
	if plugins != nil {
		// The consume log reads what the plugins did once the session ends.
		defer plugins.Close(info)
	}

	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				errChan <- fmt.Errorf("panic in client reader: %v", r)
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := clientConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						errChan <- fmt.Errorf("error reading from client: %v", err)
					}
					close(clientClosed)
					return
				}

				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					errChan <- fmt.Errorf("error unmarshalling message: %v", err)
					return
				}
				if plugins != nil {
					patched, dropped := plugins.ClientEvent(realtimeEvent.Type, message)
					if dropped {
						continue
					}
					if patched != nil {
						message, realtimeEvent = patched, &dto.RealtimeEvent{}
						if err = common.Unmarshal(message, realtimeEvent); err != nil {
							errChan <- fmt.Errorf("error unmarshalling message: %v", err)
							return
						}
					}
				}

				if _, err := accountEvent(realtimeEvent, true); err != nil {
					errChan <- err
					return
				}

				err = writeTarget(message)
				if err != nil {
					errChan <- fmt.Errorf("error writing to target: %v", err)
					return
				}

				select {
				case sendChan <- message:
				default:
				}
			}
		}
	})

	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				errChan <- fmt.Errorf("panic in target reader: %v", r)
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := targetConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						errChan <- fmt.Errorf("error reading from target: %v", err)
					}
					close(targetClosed)
					return
				}
				info.SetFirstResponseTime()
				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					errChan <- fmt.Errorf("error unmarshalling message: %v", err)
					return
				}

				quota, err := accountEvent(realtimeEvent, false)
				if err != nil {
					errChan <- err
					return
				}

				if plugins != nil {
					var responseUsage *dto.RealtimeUsage
					if realtimeEvent.Response != nil {
						responseUsage = realtimeEvent.Response.Usage
					}
					plugins.ServerEvent(realtimeEvent.Type, message, responseUsage, quota)
				} else if err = writeClient(message); err != nil {
					errChan <- fmt.Errorf("error writing to client: %v", err)
					return
				}

				select {
				case receiveChan <- message:
				default:
				}
			}
		}
	})

	select {
	case <-clientClosed:
	case <-targetClosed:
	case err := <-errChan:
		//return service.OpenAIErrorWrapper(err, "realtime_error", http.StatusInternalServerError), nil
		logger.LogError(c, common.LogText("realtime error: %s", err.Error()))
	case <-c.Done():
	}

	usageMu.Lock()
	defer usageMu.Unlock()
	usageClosed = true
	if !info.RealtimeCommitUnknown && pending != nil {
		_, _ = service.PreWssConsumeQuota(c, info, pending)
	}
	if localUsage.TotalTokens > 0 {
		_, _ = preConsumeUsage(c, info, &localUsage, &totalUsage, &previousCost)
	}
	return nil, &totalUsage
}

// Each response contributes to final settlement even when the user cannot
// reserve its full cost. The plugin receives only this response's share.
func preConsumeUsage(ctx *gin.Context, info *relaycommon.RelayInfo, usage, total *dto.RealtimeUsage, previousCost *int) (int, error) {
	addRealtimeUsage(total, usage)
	if !service.CumulativeRealtimeUsage(info) {
		return service.PreWssConsumeQuota(ctx, info, usage)
	}
	cost, err := service.PreWssConsumeQuota(ctx, info, total)
	if err != nil {
		return 0, fmt.Errorf("error consume usage: %w", err)
	}
	responseCost := max(0, cost-*previousCost)
	*previousCost = cost
	return responseCost, nil
}

func addRealtimeTokens(current, extra int) int {
	return current + min(max(extra, 0), math.MaxInt-current)
}

func addRealtimeUsage(t, u *dto.RealtimeUsage) {
	t.TotalTokens = addRealtimeTokens(t.TotalTokens, u.TotalTokens)
	t.InputTokens = addRealtimeTokens(t.InputTokens, u.InputTokens)
	t.OutputTokens = addRealtimeTokens(t.OutputTokens, u.OutputTokens)
	t.InputTokenDetails.CachedTokens = addRealtimeTokens(t.InputTokenDetails.CachedTokens, u.InputTokenDetails.CachedTokens)
	t.InputTokenDetails.TextTokens = addRealtimeTokens(t.InputTokenDetails.TextTokens, u.InputTokenDetails.TextTokens)
	t.InputTokenDetails.AudioTokens = addRealtimeTokens(t.InputTokenDetails.AudioTokens, u.InputTokenDetails.AudioTokens)
	t.OutputTokenDetails.TextTokens = addRealtimeTokens(t.OutputTokenDetails.TextTokens, u.OutputTokenDetails.TextTokens)
	t.OutputTokenDetails.AudioTokens = addRealtimeTokens(t.OutputTokenDetails.AudioTokens, u.OutputTokenDetails.AudioTokens)
}
