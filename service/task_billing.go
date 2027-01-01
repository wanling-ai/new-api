package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// InsertWalletTask commits the wallet and token charges before the poller
// can see the task. A rolled back insert leaves the reservation refundable.
func (s *BillingSession) InsertWalletTask(ctx context.Context, task *model.Task, omitColumns ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fundingErr != nil {
		return s.fundingErr
	}
	wallet, ok := s.funding.(*WalletFunding)
	if !ok || s.settling || s.fundingSettled || s.refunded {
		return errors.New("wallet session is not available for task settlement")
	}
	if s.relayInfo.IsPlayground {
		task.PrivateData.TokenId = 0
	}
	requested := task.Quota
	if err := task.InsertWithWalletSettlement(ctx, wallet.consumed, s.tokenConsumed, s.relayInfo.TokenKey, omitColumns...); err != nil {
		if errors.Is(err, model.ErrWalletCommitUncertain) {
			s.fundingErr = err
		}
		return err
	}
	if task.Quota < requested {
		s.relayInfo.UncollectedQuota = requested - task.Quota
		s.relayInfo.PriceData.Quota = task.Quota
	}
	s.relayInfo.CreditConsumed = task.PrivateData.CreditConsumed
	s.fundingSettled = true
	s.settled = true
	return nil
}

// LogTaskConsumption 记录任务消费日志和统计信息（仅记录，不涉及实际扣费）。
// 实际扣费已由 BillingSession（PreConsumeBilling + SettleBilling）完成。
func LogTaskConsumption(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) {
	tokenName := c.GetString("token_name")
	logContent := []*common.Message{common.NewMessage("Action {{action}}", map[string]any{"action": info.Action})}
	// 支持任务仅按次计费
	if common.StringsContains(constant.TaskPricePatches, info.OriginModelName) {
		logContent = append(logContent, common.NewMessage("Billed per request"))
	} else {
		var contents []string
		if otherRatios := info.PriceData.OtherRatios(); len(otherRatios) > 0 {
			for key, ra := range otherRatios {
				if 1.0 != ra {
					contents = append(contents, fmt.Sprintf("%s: %.2f", key, ra))
				}
			}
		}
		if snap := info.TieredBillingSnapshot; snap != nil {
			for key, value := range snap.UsageFacts {
				contents = append(contents, fmt.Sprintf("%s: %v", key, value))
			}
		}
		if len(contents) > 0 {
			logContent = append(logContent, common.NewMessage("Billing parameters: {{params}}", map[string]any{"params": strings.Join(contents, ", ")}))
		}
	}
	other := TaskConsumptionOther(c, info, task)
	if info.UncollectedQuota > 0 {
		other.SetAdmin("credit_limit_shortfall", info.UncollectedQuota)
	}
	var cost *model.TaskCostSnapshot
	if task != nil && task.PrivateData.BillingContext != nil {
		cost = task.PrivateData.BillingContext.CostSnapshot
	}
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		TaskCost:       cost,
		CreditConsumed: info.CreditConsumed,
		ChannelId:      info.ChannelId,
		ModelName:      info.OriginModelName,
		TokenName:      tokenName,
		Quota:          info.PriceData.Quota,
		Content:        logContent,
		TokenId:        info.TokenId,
		Group:          info.UsingGroup,
		Other:          other,
		// Task submit billing tracks the group-ratio-1 charge alongside Quota.
		StandardQuota: info.PriceData.StandardQuota,
	})
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, info.PriceData.Quota)
	model.UpdateChannelUsedQuota(info.ChannelId, info.PriceData.Quota)
}

// TaskConsumptionOther records the same provider, validated usage and pricing
// snapshot for a completed task and a channel-test quote. Quoting a test must
// not increment the user's or channel's usage counters.
func TaskConsumptionOther(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) *model.LogOther {
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("request_path", c.Request.URL.Path)
	if taskDeliveredInline(c, task) {
		other.SetPublic("task_sync", true)
	}
	other.SetPublic("model_price", info.PriceData.ModelPrice)
	if info.PriceData.ModelRatio > 0 {
		other.SetPublic("model_ratio", info.PriceData.ModelRatio)
	}
	other.SetPublic("group_ratio", info.PriceData.GroupRatioInfo.GroupRatio)
	if info.PriceData.GroupRatioInfo.HasSpecialRatio {
		other.SetPublic("user_group_ratio", info.PriceData.GroupRatioInfo.GroupSpecialRatio)
	}
	if info.IsModelMapped {
		other.SetPublic("is_model_mapped", true)
		other.SetPublic("upstream_model_name", info.UpstreamModelName)
	}
	if snap := info.TieredBillingSnapshot; snap != nil {
		other.SetPublic("billing_mode", "tiered_expr")
		other.SetPublic("expr_b64", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)))
		other.SetPublic("matched_tier", snap.EstimatedTier)
		if len(snap.UsageFacts) > 0 {
			other.SetPublic("usage_facts", snap.UsageFacts)
		}
		setTaskImageCount(other, snap.UsageFacts["image_count"])
	} else {
		setTaskImageCount(other, info.PriceData.OtherRatios()["image_count"])
	}
	appendTaskLogInfo(task, other)
	attachQuotaSaturation(c, info, other)
	if len(info.RequestPluginSteps) > 0 {
		other.SetAdmin("request_plugins", info.RequestPluginSteps)
	}
	appendRequestPluginRecord(info, other)
	if info.IsChannelTest {
		other.SetPublic("is_channel_test", true)
		AppendTaskPluginContextAuditInfo(c, other)
	}
	if info.TaskPriceSource != "" {
		other.SetAdmin("task_price_source", info.TaskPriceSource)
		other.SetAdmin("task_price_model", info.TaskPriceModel)
	}
	return other
}

// ---------------------------------------------------------------------------
// 异步任务计费辅助函数
// ---------------------------------------------------------------------------

// resolveTokenKey 通过 TokenId 运行时获取令牌 Key（用于 Redis 缓存操作）。
// 如果令牌已被删除或查询失败，返回空字符串。
func resolveTokenKey(ctx context.Context, tokenId int, taskID string) string {
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("failed to get token key (tokenId=%d, task=%s): %s", tokenId, taskID, err.Error()))
		return ""
	}
	return token.Key
}

// taskIsSubscription 判断任务是否通过订阅计费。
func taskIsSubscription(task *model.Task) bool {
	return task.PrivateData.BillingSource == BillingSourceSubscription && task.PrivateData.SubscriptionId > 0
}

// taskAdjustFunding posts a wallet or subscription delta. A credit refund claims
// the persisted quota before returning cash or reversing outstanding debt.
func taskAdjustFunding(task *model.Task, delta int) (changed bool, credit int, err error) {
	if taskIsSubscription(task) {
		_, err = model.SettleUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta))
	} else if delta > 0 {
		if task.ID > 0 {
			return task.ChargeWalletAdjustment(delta)
		}
		credit, err = model.ChargeLegacyWalletWithUsage(task.UserId, delta, task.CustomerBillAdjustment("charge", task.Quota))
		task.PrivateData.CreditConsumed += credit
	} else if task.ID > 0 {
		return task.RefundWalletQuota(-delta)
	} else {
		credit, err = model.RefundWalletCreditWithUsage(task.UserId, -delta, task.PrivateData.CreditConsumed, task.CustomerBillAdjustment("refund", task.Quota))
		task.PrivateData.CreditConsumed -= credit
	}
	return err == nil, credit, err
}

// taskAdjustTokenQuota 调整任务的令牌额度，delta > 0 表示扣费，delta < 0 表示退还。
// 需要通过 resolveTokenKey 运行时获取 key（不从 PrivateData 中读取）。
func taskAdjustTokenQuota(ctx context.Context, task *model.Task, delta int) {
	if task.PrivateData.TokenId <= 0 || delta == 0 {
		return
	}
	tokenKey := resolveTokenKey(ctx, task.PrivateData.TokenId, task.TaskID)
	if tokenKey == "" {
		return
	}
	var err error
	if delta > 0 {
		err = model.DecreaseTokenQuota(task.PrivateData.TokenId, tokenKey, delta)
	} else {
		err = model.IncreaseTokenQuota(task.PrivateData.TokenId, tokenKey, -delta)
	}
	if err != nil {
		logger.LogWarn(ctx, common.LogText("failed to adjust token quota (delta=%d, task=%s): %s", delta, task.TaskID, err.Error()))
	}
}

// taskBillingOther 从 task 的 BillingContext 构建日志 Other 字段。
func taskBillingOther(task *model.Task) *model.LogOther {
	other := model.NewLogOther()
	// 前端列表按 is_task 选择任务档位渲染分支,缺失会把差额/退款日志误判成普通 relay 动态计费
	other.SetPublic("is_task", true)
	if bc := task.PrivateData.BillingContext; bc != nil {
		other.SetPublic("model_price", bc.ModelPrice)
		if bc.ModelRatio > 0 {
			other.SetPublic("model_ratio", bc.ModelRatio)
		}
		other.SetPublic("group_ratio", bc.GroupRatio)
		priceData := taskBillingContextPriceData(bc)
		if priceData != nil {
			for k, v := range priceData.OtherRatios() {
				if !other.SetPublic(k, v) {
					common.SysError(common.LogText("task billing other ratio key rejected: %s", k))
				}
			}
		}
		if snap := bc.TieredSnapshot; snap != nil {
			// Log the matched sale rate without changing the frozen adjustment divisor.
			if snap.ModelDiscount != nil {
				other.SetPublic("group_ratio", snap.GroupRatioFor(snap.EstimatedTier, snap.UsageFacts))
			}
			other.SetPublic("billing_mode", "tiered_expr")
			other.SetPublic("expr_b64", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)))
			other.SetPublic("matched_tier", snap.EstimatedTier)
			if len(snap.UsageFacts) > 0 {
				other.SetPublic("usage_facts", snap.UsageFacts)
			}
			setTaskImageCount(other, snap.UsageFacts["image_count"])
		} else if priceData != nil {
			setTaskImageCount(other, priceData.OtherRatios()["image_count"])
		}
	}
	props := task.Properties
	if props.UpstreamModelName != "" && props.UpstreamModelName != props.OriginModelName {
		other.SetPublic("is_model_mapped", true)
		other.SetPublic("upstream_model_name", props.UpstreamModelName)
	}
	appendTaskLogInfo(task, other)
	return other
}

// setTaskImageCount publishes the billed image quantity of an image task as
// other.image_count, the same field the HTTP image relay writes, so the log
// detail shows one "billable image count" regardless of the serving path. The
// value is a host-validated count fact (at most dto.MaxImageN), never a quota.
func setTaskImageCount(other *model.LogOther, value any) {
	count, ok := value.(float64)
	if !ok || count < 0 || count > float64(dto.MaxImageN) {
		return
	}
	other.SetPublic("image_count", common.QuotaRound(count))
}

// taskDeliveredInline reports whether the submitting HTTP request itself
// returns the task deliverable: the upstream completed immediately, or the
// request came through the synchronous OpenAI Images protocol, where the host
// waits for an asynchronous upstream task before answering. The usage log
// presents such requests as synchronous instead of as asynchronous jobs.
func taskDeliveredInline(c *gin.Context, task *model.Task) bool {
	if task != nil && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
		return true
	}
	pinnedValue, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint)
	if !exists {
		return false
	}
	pinned, ok := pinnedValue.(jsplugin.PinnedEndpoint)
	return ok && pinned.Protocol == jsplugin.ProtocolOpenAIImage
}

func appendTaskLogInfo(task *model.Task, other *model.LogOther) {
	if task == nil || other == nil {
		return
	}
	if task.TaskID != "" {
		other.SetPublic("task_id", task.TaskID)
	}
	if task.PrivateData.ResultDiscarded {
		// The result was delivered inline and the upstream snapshot was not
		// persisted, so no artifact can be retrieved for this task.
		other.SetPublic("result_discarded", true)
	}
	if task.PrivateData.Execution != nil {
		AppendTaskPluginAuditInfo(other, task.PrivateData.Execution.TaskPlugin)
	}
	if task.PrivateData.UpstreamTaskID == "" && task.PrivateData.NodeName == "" {
		return
	}
	if task.PrivateData.UpstreamTaskID != "" {
		other.SetRoot("upstream_task_id", task.PrivateData.UpstreamTaskID)
	}
	if task.PrivateData.NodeName != "" {
		other.SetRoot("node_name", task.PrivateData.NodeName)
	}
}

func taskBillingContextPriceData(bc *model.TaskBillingContext) *types.PriceData {
	if bc == nil || len(bc.OtherRatios) == 0 {
		return nil
	}
	priceData := &types.PriceData{}
	if !priceData.ReplaceOtherRatios(bc.OtherRatios) {
		return nil
	}
	return priceData
}

// taskModelName 从 BillingContext 或 Properties 中获取模型名称。
func taskModelName(task *model.Task) string {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		return bc.OriginModelName
	}
	return task.Properties.OriginModelName
}

// RefundTaskQuota 统一的任务失败退款逻辑。
// 当异步任务失败时，退还资金与令牌额度，并回减用户和渠道用量。
// 返回资金来源是否已成功退还；失败时保留 quota，供显式重试或人工对账。
func RefundTaskQuota(ctx context.Context, task *model.Task, reason string) bool {
	_, err := refundTaskQuota(ctx, task, nil, reason)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("failed to refund the funding source, task %s: %s", task.TaskID, err.Error()))
	}
	return err == nil
}

func refundTaskQuota(ctx context.Context, task *model.Task, from *model.TaskStatus, reason string) (bool, error) {
	quota := task.Quota
	if quota <= 0 {
		if from == nil {
			return true, nil
		}
		won, err := task.UpdateWithStatus(*from)
		bc := task.PrivateData.BillingContext
		if err != nil || !won || bc == nil {
			return won, err
		}
		if cost := bc.CostSnapshot; cost != nil && !cost.LogDisabled && cost.StandardQuota > 0 {
			recordTaskRefund(task, 0, 0, reason)
		}
		return true, nil
	}

	var refunded bool
	var credit int
	var err error
	if from != nil {
		var subscriptionID int
		if taskIsSubscription(task) {
			subscriptionID = task.PrivateData.SubscriptionId
		}
		refunded, credit, err = task.FailAndRefund(ctx, *from, subscriptionID)
	} else {
		refunded, credit, err = taskAdjustFunding(task, -quota)
	}
	if err != nil || !refunded {
		return refunded, err
	}
	if from == nil {
		taskAdjustTokenQuota(ctx, task, -quota)
	}
	recordTaskRefund(task, quota, credit, reason)

	// Wallet refunds and terminal transitions clear the marker in their
	// transaction. An explicit subscription refund still uses the old entry.
	if task.Quota != 0 {
		task.Quota = 0
		if err := task.UpdateQuota(); err != nil {
			logger.LogError(ctx, common.LogText("refund succeeded but clearing the task quota failed, task %s: %s", task.TaskID, err.Error()))
		}
	}
	return true, nil
}

func recordTaskRefund(task *model.Task, quota, creditRefund int, reason string) {
	if quota > 0 {
		model.UpdateUserUsedQuota(task.UserId, -quota)
		model.UpdateChannelUsedQuota(task.ChannelId, -quota)
	}
	other := taskBillingOther(task)
	other.SetPublic("task_id", task.TaskID)
	other.SetPublic("reason", reason)
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		TaskBilling:    task.PrivateData.BillingContext,
		StandardQuota:  taskStandardQuota(task, quota, 0),
		NodeName:       task.PrivateData.NodeName,
		CreditConsumed: creditRefund,
		UserId:         task.UserId,
		LogType:        model.LogTypeRefund,
		ChannelId:      task.ChannelId,
		ModelName:      taskModelName(task),
		Quota:          quota,
		TokenId:        task.PrivateData.TokenId,
		Group:          task.Group,
		Other:          other,
	})
}

// RecalculateTaskQuota 通用的异步差额结算。
// actualQuota 是任务完成后的实际应扣额度，与预扣额度 (task.Quota) 做差额结算。
// reason 写入日志内容（例如按 token 重算或 adaptor 调整）。
// clamps 可选：若计算 actualQuota 时发生额度饱和，将其记入日志 admin_info（仅管理员可见）。
func RecalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason *common.Message, clamps ...*common.QuotaClamp) {
	if actualQuota < 0 {
		return
	}
	preConsumedQuota := task.Quota
	quotaDelta := actualQuota - preConsumedQuota
	// A credit ceiling changes the wallet debit, not the usage already
	// booked at submission. Preserve the original group ratio for repricing.
	quoted := preConsumedQuota
	if bc := task.PrivateData.BillingContext; bc != nil && bc.CostSnapshot != nil && bc.CostSnapshot.CappedQuote > 0 {
		quoted = bc.CostSnapshot.CappedQuote
	}
	costDelta := actualQuota - quoted
	standard := taskStandardQuota(task, max(costDelta, -costDelta), actualQuota)
	if quotaDelta == 0 && costDelta == 0 {
		logger.LogInfo(ctx, common.LogText("task %s pre-consumed quota matches the actual quota (%s, %s)",
			task.TaskID, logger.LogQuota(actualQuota), reason.Error()))
		return
	}

	logger.LogInfo(ctx, common.LogText("task %s settles the difference: delta=%s (actual %s, pre-consumed %s, %s)",
		task.TaskID,
		logger.LogQuota(quotaDelta),
		logger.LogQuota(actualQuota),
		logger.LogQuota(preConsumedQuota),
		reason.Error(),
	))

	// 调整资金来源
	creditDelta := 0
	if quotaDelta != 0 {
		var changed bool
		var err error
		changed, creditDelta, err = taskAdjustFunding(task, quotaDelta)
		if err != nil {
			logger.LogError(ctx, common.LogText("failed to adjust funding for the difference, task %s: %s", task.TaskID, err.Error()))
			return
		}

		if !changed {
			return
		}
	}

	// Only the posted share may be charged to the token or refunded later.
	shortfall := 0
	if quotaDelta > 0 && !taskIsSubscription(task) && task.ID > 0 {
		shortfall = task.PrivateData.CreditShortfall
		quotaDelta -= shortfall
		actualQuota -= shortfall
	}
	if quotaDelta == 0 && standard == 0 {
		return
	}
	taskAdjustTokenQuota(ctx, task, quotaDelta)

	if task.Quota != actualQuota {
		task.Quota = actualQuota
		if err := task.UpdateQuota(); err != nil {
			logger.LogError(ctx, common.LogText("failed to write back the settled task quota, task %s: %s", task.TaskID, err.Error()))
		}
	}

	// 提交阶段已经累计过一次请求；结算阶段只调整最终用量。
	model.UpdateUserUsedQuota(task.UserId, quotaDelta)
	model.UpdateChannelUsedQuota(task.ChannelId, quotaDelta)

	var logType int
	var logQuota int
	if quotaDelta > 0 || (quotaDelta == 0 && costDelta > 0) {
		logType = model.LogTypeConsume
		logQuota = quotaDelta
	} else {
		logType = model.LogTypeRefund
		logQuota = -quotaDelta
	}
	other := taskBillingOther(task)
	other.SetPublic("task_id", task.TaskID)
	other.SetPublic("pre_consumed_quota", preConsumedQuota)
	other.SetPublic("actual_quota", actualQuota)
	if shortfall > 0 {
		other.SetAdmin("credit_limit_shortfall", shortfall)
	}
	for _, clamp := range clamps {
		attachQuotaSaturationToOther(other, clamp)
	}
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		TaskBilling:    task.PrivateData.BillingContext,
		CreditConsumed: creditDelta,
		UserId:         task.UserId,
		LogType:        logType,
		Content:        []*common.Message{reason},
		ChannelId:      task.ChannelId,
		ModelName:      taskModelName(task),
		Quota:          logQuota,
		TokenId:        task.PrivateData.TokenId,
		Group:          task.Group,
		Other:          other,
		NodeName:       task.PrivateData.NodeName,
		StandardQuota:  standard,
		ReverseCost:    costDelta < 0,
		CostOnly:       quotaDelta == 0,
	})
}

// Adjustments use the submission ratio. A full refund can reverse the exact
// original amount even if the customer paid zero or the charge was rounded.
func taskStandardQuota(task *model.Task, delta, remaining int) int {
	bc := task.PrivateData.BillingContext
	if bc == nil {
		return standardQuotaFromGroupDelta(delta, 1)
	}
	if remaining == 0 && bc.CostSnapshot != nil {
		return bc.CostSnapshot.StandardQuota
	}
	return standardQuotaFromGroupDelta(delta, bc.GroupRatio)
}

// RecalculateTaskQuotaByTokens 根据实际 token 消耗重新计费（异步差额结算）。
// 当任务成功且返回了 totalTokens 时，根据模型倍率和分组倍率重新计算实际扣费额度，
// 与预扣费的差额进行补扣或退还。支持钱包和订阅计费来源。
func RecalculateTaskQuotaByTokens(ctx context.Context, task *model.Task, totalTokens int) bool {
	actualQuota, reason, clamp := taskQuotaByTokens(task, totalTokens)
	if reason == nil {
		return false
	}
	RecalculateTaskQuota(ctx, task, actualQuota, reason, clamp)
	return true
}

func taskQuotaByTokens(task *model.Task, totalTokens int) (int, *common.Message, *common.QuotaClamp) {
	if totalTokens <= 0 {
		return 0, nil, nil
	}

	modelName := taskModelName(task)

	// 获取模型价格和倍率
	modelRatio, hasRatioSetting, _ := ratio_setting.GetModelRatio(modelName)
	// 只有配置了倍率(非固定价格)时才按 token 重新计费
	if !hasRatioSetting || modelRatio <= 0 {
		return 0, nil, nil
	}

	// 获取用户和组的倍率信息
	group := task.Group
	if group == "" {
		user, err := model.GetUserById(task.UserId, false)
		if err == nil {
			group = user.Group
		}
	}
	if group == "" {
		return 0, nil, nil
	}

	finalGroupRatio := GetUserGroupRatio(group, group)
	if bc := task.PrivateData.BillingContext; bc != nil && bc.UserGroup != "" {
		rate, rules, _ := ratio_setting.GetGroupPricing(bc.UserGroup, group)
		if rule := billingexpr.BindDiscount(rules, modelName, rate); rule != nil {
			finalGroupRatio = rule.Ratio
		}
	}

	// 计算 OtherRatios 乘积（视频折扣、时长等）
	otherMultiplier := 1.0
	if priceData := taskBillingContextPriceData(task.PrivateData.BillingContext); priceData != nil {
		otherMultiplier = priceData.OtherRatioMultiplier()
	}

	// 计算实际应扣费额度: totalTokens * modelRatio * groupRatio * otherMultiplier（饱和转换，防止溢出成负数）
	actualQuota, clamp := common.QuotaFromFloatChecked(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)

	reason := common.NewMessage("Recalculated from tokens: tokens {{tokens}}, model ratio {{model_ratio}}, group ratio {{group_ratio}}, other multiplier {{other_multiplier}}", map[string]any{
		"tokens":           totalTokens,
		"model_ratio":      fmt.Sprintf("%.2f", modelRatio),
		"group_ratio":      fmt.Sprintf("%.2f", finalGroupRatio),
		"other_multiplier": fmt.Sprintf("%.4f", otherMultiplier),
	})
	return actualQuota, reason, clamp
}

// EvaluateTaskCompletionUsage evaluates actual facts against the frozen task
// expression. It neither mutates the snapshot nor moves funds: synchronous
// submission and polling have different persistence and settlement barriers.
func EvaluateTaskCompletionUsage(snap *billingexpr.BillingSnapshot, facts map[string]any) (billingexpr.TieredResult, map[string]any, error) {
	if snap == nil {
		return billingexpr.TieredResult{}, nil, fmt.Errorf("task billing snapshot is missing")
	}
	usage := make(map[string]any, len(snap.UsageFacts)+len(facts))
	maps.Copy(usage, snap.UsageFacts)
	maps.Copy(usage, facts)
	result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
	if err == nil && (result.ActualQuotaBeforeGroup < 0 || math.IsNaN(result.ActualQuotaBeforeGroup)) {
		err = fmt.Errorf("task completion expression produced an invalid cost")
	}
	return result, usage, err
}
