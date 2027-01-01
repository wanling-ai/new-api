package model

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	commonRelay "github.com/QuantumNous/new-api/relay/common"
	"gorm.io/gorm"
)

func (t *Task) CustomerBillUsage() CustomerBillUsage {
	usage := CustomerBillUsage{Reference: "task:" + t.TaskID, ModelName: t.Properties.OriginModelName,
		TokenID: t.PrivateData.TokenId, ChannelID: t.ChannelId, GroupName: t.Group}
	if billing := t.PrivateData.BillingContext; billing != nil {
		if billing.OriginModelName != "" {
			usage.ModelName = billing.OriginModelName
		}
		usage.Images = billTaskQuantity(billing.OtherRatios["image_count"])
		usage.Seconds = billTaskQuantity(billing.OtherRatios["seconds"])
		if billing.TieredSnapshot != nil {
			facts := billing.TieredSnapshot.UsageFacts
			usage.Images = max(usage.Images, billTaskQuantity(facts["image_count"]))
			if seconds, ok := parseBillTaskQuantity(facts["seconds"]); ok {
				usage.Seconds = seconds
			}
		}
	}
	return usage
}

func billTaskQuantity(value any) int64 {
	quantity, _ := parseBillTaskQuantity(value)
	return quantity
}

func parseBillTaskQuantity(value any) (int64, bool) {
	number, err := strconv.ParseFloat(fmt.Sprint(value), 64)
	if err != nil || number < 0 || number >= math.MaxInt64 || math.IsNaN(number) || math.Trunc(number) != number {
		return 0, false
	}
	return int64(number), true
}

// A completed task may report different quantities even if the final charge
// is unchanged. Persist the correction with the terminal state transition.
func (t *Task) UpdateWithCustomerBillUsage(from TaskStatus, result *commonRelay.TaskInfo) (bool, error) {
	if result == nil {
		return t.UpdateWithStatus(from)
	}
	images, hasImages := parseBillTaskQuantity(result.UsageFacts["image_count"])
	seconds, hasSeconds := parseBillTaskQuantity(result.UsageFacts["seconds"])
	input, hasInput := parseBillTaskQuantity(result.UsageFacts["input_tokens"])
	output, hasOutput := parseBillTaskQuantity(result.UsageFacts["output_tokens"])
	// Some providers use these compatibility fields for credits or other
	// billing units. Dedicated input/output token facts still take precedence.
	_, reportsUnits := result.UsageFacts["units"]
	_, reportsUpstreamUnits := result.UsageFacts["upstreamUnits"]
	execution := t.PrivateData.Execution
	klingTask := execution != nil && execution.TaskPlugin != nil && execution.TaskPlugin.Key == "kling"
	if result.TotalTokens > 0 && !reportsUnits && !reportsUpstreamUnits && !klingTask {
		if !hasInput && result.CompletionTokens > 0 && result.TotalTokens >= result.CompletionTokens {
			input, hasInput = int64(result.TotalTokens-result.CompletionTokens), true
		}
		if !hasOutput && result.CompletionTokens > 0 {
			output, hasOutput = int64(result.CompletionTokens), true
		}
	}
	if !hasImages && !hasSeconds && !hasInput && !hasOutput {
		return t.UpdateWithStatus(from)
	}
	var won bool
	err := DB.Transaction(func(tx *gorm.DB) error {
		updated, err := t.updateWithStatus(tx, from)
		if err != nil || !updated {
			return err
		}
		won = true
		var user User
		if err := tx.Select("customer_billing_started_at").Where("id = ?", t.UserId).Limit(1).Find(&user).Error; err != nil || user.CustomerBillingStartedAt == 0 {
			return err
		}
		account, err := creditUserForUpdate(tx, t.UserId)
		if err != nil {
			return err
		}
		if err := lockForUpdate(account).Select("customer_billing_started_at").Take(&user).Error; err != nil {
			return err
		}
		usage := t.CustomerBillUsage().adjustment("usage", 0)
		origin, err := findCustomerBillOrigin(lockForUpdate(tx), t.UserId, usage.ParentReference)
		if err != nil || origin.Id == 0 || origin.LegacyOrigin {
			return err
		}
		if hasImages {
			usage.Images = images - origin.Images
		}
		if hasSeconds {
			usage.Seconds = seconds - origin.Seconds
		}
		if hasInput {
			usage.InputTokens = input - origin.InputTokens
		}
		if hasOutput {
			usage.OutputTokens = output - origin.OutputTokens
		}
		if usage.Images == 0 && usage.Seconds == 0 && usage.InputTokens == 0 && usage.OutputTokens == 0 {
			return nil
		}
		usage.ModelName, usage.OccurredAt = origin.ModelName, common.GetTimestamp()
		return tx.Create(&CustomerBillEvent{UserID: t.UserId, EventKey: customerBillKey(usage.Reference, customerBillUsageChange),
			Kind: customerBillUsageChange, ParentID: origin.Id, BillID: origin.BillID, PeriodAt: origin.PeriodAt, CustomerBillUsage: usage}).Error
	})
	return won && err == nil, err
}

func (usage CustomerBillUsage) adjustment(kind string, before int) CustomerBillUsage {
	return CustomerBillUsage{Reference: usage.Reference + ":" + kind + ":" + strconv.Itoa(before), ParentReference: usage.Reference,
		Adjustment: true, ModelName: usage.ModelName, TokenID: usage.TokenID, ChannelID: usage.ChannelID, GroupName: usage.GroupName}
}

func (t *Task) CustomerBillAdjustment(kind string, before int) CustomerBillUsage {
	return t.CustomerBillUsage().adjustment(kind, before)
}

func (t *Midjourney) customerBillUsage() CustomerBillUsage {
	reference := "midjourney:" + t.MjId
	if t.CustomerBillLocalReference {
		reference = "midjourney-task:" + strconv.Itoa(t.Id)
	}
	return CustomerBillUsage{Reference: reference, ModelName: MidjourneyBillingModelName(t.Action), TokenID: t.TokenId, ChannelID: t.GetBillingChannelId()}
}

func MidjourneyBillingModelName(action string) string {
	if action == constant.MjActionSwapFace {
		return "swap_face"
	}
	return "mj_" + strings.ToLower(action)
}

// A stale poller cannot collect a second delta. The new task amount and the
// wallet debit share the transaction with the bill event.
func (t *Task) ChargeWalletAdjustment(delta int) (won bool, credit int, err error) {
	before := t.Quota
	if t.PrivateData.CreditShortfall > 0 {
		return false, 0, nil
	}
	data := t.PrivateData
	var posted WalletSettlement
	err = walletTransaction(DB, func(tx *gorm.DB) error {
		row := tx.Model(&Task{}).Where("id = ? AND user_id = ? AND quota = ?", t.ID, t.UserId, before)
		claim := row.UpdateColumn("quota", before+delta)
		if claim.Error != nil || claim.RowsAffected == 0 {
			return claim.Error
		}
		var chargeErr error
		credit, chargeErr = applyWalletCharge(tx, t.UserId, 0, delta, false, &posted, t.CustomerBillAdjustment("charge", before))
		if chargeErr != nil {
			return chargeErr
		}
		data.CreditConsumed += credit
		data.CreditShortfall = posted.Uncollected
		if err := tx.Model(&Task{}).Where("id = ?", t.ID).Updates(map[string]any{"private_data": data, "quota": before + delta - posted.Uncollected}).Error; err != nil {
			return err
		}
		won = true
		return nil
	})
	if err != nil || !won {
		return false, 0, err
	}
	delta -= posted.Uncollected
	t.Quota = before + delta
	t.PrivateData = data
	syncWalletQuotaCache(t.UserId, credit-delta, "task billing adjustment")
	return true, credit, nil
}
