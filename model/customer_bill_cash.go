package model

import (
	"errors"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func (bill CustomerBill) currencyRate() (decimal.Decimal, error) {
	rate, err := decimal.NewFromString(bill.CNYPerQuota)
	if err != nil || !rate.IsPositive() {
		return decimal.Zero, ErrCustomerBillCurrency
	}
	return rate, nil
}

// A positive balance always has a payable amount. The minimum collectible
// amount for a statement is one fen, even if its usage costs less.
func customerBillPayableFen(rate decimal.Decimal, quota int64, offset decimal.Decimal) decimal.Decimal {
	if quota <= 0 {
		return decimal.Zero
	}
	return decimal.Max(decimal.NewFromInt(1), rate.Mul(decimal.NewFromInt(quota)).Shift(2).Add(offset).Round(0))
}

func (event CustomerBillEvent) cashRemainder() (decimal.Decimal, error) {
	if event.CashRemainderFen == "" {
		return decimal.Zero, nil
	}
	return decimal.NewFromString(event.CashRemainderFen)
}

func customerBillOffsets(db *gorm.DB, ids []int) (map[int]decimal.Decimal, error) {
	var adjusted []CustomerBillEvent
	if err := db.Select("bill_id", "cash_remainder_fen").Where("bill_id IN ? AND remaining_quota > 0", ids).
		Where("cash_remainder_fen <> ? AND cash_remainder_fen <> ?", "", "0").Find(&adjusted).Error; err != nil {
		return nil, err
	}
	offsets := make(map[int]decimal.Decimal, len(adjusted))
	for _, event := range adjusted {
		offset, err := event.cashRemainder()
		if err != nil {
			return nil, err
		}
		offsets[event.BillID] = offsets[event.BillID].Add(offset)
	}
	return offsets, nil
}

func (bill CustomerBill) payableCNY(quota int64, offset decimal.Decimal) (string, error) {
	rate, err := bill.currencyRate()
	if err != nil {
		return "", err
	}
	return customerBillPayableFen(rate, quota, offset).Shift(-2).StringFixed(2), nil
}

func (bill CustomerBill) OriginalDueCNY() (string, error) {
	return bill.payableCNY(bill.OriginalDueQuota, decimal.Zero)
}

func customerBillRepaidBeforeIssue(db *gorm.DB, view CustomerBillView) (string, error) {
	events := customerBillEvents(db, view.UserID, CustomerBillPeriod{Start: view.Start, End: view.End, Due: view.Due})
	var allocated struct{ Quota, Fen int64 }
	if err := db.Model(&CustomerBillAllocation{}).Where("event_id IN (?) AND applied_fen IS NOT NULL", events.Select("id")).
		Select("COALESCE(SUM(quota), 0) AS quota, COALESCE(SUM(applied_fen), 0) AS fen").Scan(&allocated).Error; err != nil {
		return "", err
	}
	rate, err := view.currencyRate()
	if err != nil {
		return "", err
	}
	return decimal.NewFromInt(allocated.Fen).Shift(-2).
		Add(rate.Mul(decimal.NewFromInt(view.RepaidAtIssueQuota - allocated.Quota))).StringFixed(2), nil
}

func (view *CustomerBillView) setCustomerBillPaymentAmounts() error {
	rate, err := view.currencyRate()
	if err != nil {
		return err
	}
	var pricedQuota int64
	totalApplied := decimal.Zero
	for i := range view.Payments {
		payment := &view.Payments[i]
		view.RepaidQuota += payment.Quota
		amount := rate.Mul(decimal.NewFromInt(payment.Quota))
		if payment.AppliedFen != nil {
			amount = decimal.NewFromInt(*payment.AppliedFen).Shift(-2)
			pricedQuota += payment.Quota
			totalApplied = totalApplied.Add(amount)
		}
		payment.AppliedCNY = amount.StringFixed(2)
	}
	quotaRepaid := view.RepaidQuota - pricedQuota
	total := totalApplied.Add(rate.Mul(decimal.NewFromInt(quotaRepaid))).Round(2)
	before := rate.Mul(decimal.NewFromInt(view.RepaidAtIssueQuota)).Round(2)
	if view.RepaidAtIssueCNY != "" {
		before, err = decimal.NewFromString(view.RepaidAtIssueCNY)
		if err != nil {
			return err
		}
	}
	view.RepaidAtIssueCNY = before.StringFixed(2)
	view.RepaidCNY = total.StringFixed(2)
	view.RepaidAfterIssueCNY = total.Sub(before).StringFixed(2)
	return nil
}

const customerBillAllocationBatchSize = 200

type customerBillAllocationBatch struct {
	allocations  []CustomerBillAllocation
	paidEvents   []int
	remainders   map[int]int64
	eventOffsets map[int]string
}

type customerBillCashPlan struct {
	customerBillAllocationBatch
	repaidQuota int64
	walletQuota int64
	walletFen   int64
}

// The receipt transaction already holds the account lock. Pricing and event
// selection here reflect the debt that exists before this receipt is committed.
func planCustomerBillCashInflow(tx *gorm.DB, user User, entry FundEntry) (*customerBillCashPlan, error) {
	if user.CustomerBillingStartedAt == 0 || user.CreditUsed <= 0 {
		return nil, nil
	}
	// A receipt written by a previous version may need to be matched first.
	// Roll back partial replay before recording a receipt that still needs review.
	err := tx.Transaction(func(tx *gorm.DB) error {
		_, err := reconcileCustomerBillPayments(tx, user)
		return err
	})
	if errors.Is(err, ErrCustomerBillBalance) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var events []CustomerBillEvent
	if err := tx.Select("id", "bill_id", "remaining_quota", "cash_remainder_fen").
		Where("user_id = ? AND remaining_quota > 0", user.Id).
		Order("period_at ASC, occurred_at ASC, id ASC").Find(&events).Error; err != nil {
		return nil, err
	}
	var outstanding int64
	for _, event := range events {
		if event.RemainingQuota > int64(user.CreditUsed)-outstanding {
			return nil, nil
		}
		outstanding += event.RemainingQuota
	}
	if outstanding != int64(user.CreditUsed) {
		// Keep the actual receipt in the account ledger. The bill remains
		// pending until its missing usage is reconciled.
		return nil, nil
	}
	plan := &customerBillCashPlan{walletQuota: entry.QuotaDelta, walletFen: entry.CashFen}
	if !slices.ContainsFunc(events, func(event CustomerBillEvent) bool { return event.BillID != 0 }) {
		plan.repaidQuota = min(entry.QuotaDelta, outstanding)
		plan.walletQuota -= plan.repaidQuota
		var applied *decimal.Decimal
		if entry.CashFen > 0 {
			fen := receiptProportionalFen(entry, plan.repaidQuota)
			plan.walletFen -= fen
			value := decimal.NewFromInt(fen)
			applied = &value
		}
		plan.allocateQuota(events, plan.repaidQuota, applied)
		return plan, nil
	}

	// One issued period occupies a contiguous part of the FIFO order. Opening
	// debt and unissued usage are priced using the receipt's quota conversion.
	cashReceipt := entry.CashFen > 0
	quoteQuota, quoteFen := decimal.NewFromInt(entry.QuotaDelta), decimal.NewFromInt(entry.CashFen)
	// Track fen with the original quota as the denominator. This lets older,
	// unissued debt consume a fraction of a fen without taking a whole fen
	// away from remaining debt or the wallet.
	cashNumerator := quoteFen.Mul(quoteQuota)
settlement:
	for len(events) > 0 && ((!cashReceipt && plan.walletQuota > 0) || cashNumerator.IsPositive()) {
		billID := events[0].BillID
		var groupQuota int64
		end := 0
		for end < len(events) && events[end].BillID == billID {
			groupQuota += events[end].RemainingQuota
			end++
		}
		group := events[:end]
		events = events[end:]
		var bill CustomerBill
		if billID != 0 {
			if err := tx.Select("id", "cny_per_quota").Where("user_id = ?", user.Id).First(&bill, billID).Error; err != nil {
				return nil, err
			}
		}
		switch {
		case !cashReceipt:
			if err := plan.applyQuota(bill, group, groupQuota); err != nil {
				return nil, err
			}
		case billID == 0:
			available, _ := cashNumerator.QuoRem(quoteFen, 0)
			quota, err := common.WalletQuotaFromDecimalStrict(decimal.Min(available, decimal.NewFromInt(groupQuota)))
			if err != nil {
				return nil, err
			}
			remaining := cashNumerator.Sub(quoteFen.Mul(decimal.NewFromInt(int64(quota))))
			applied := cashNumerator.DivRound(quoteQuota, 0).Sub(remaining.DivRound(quoteQuota, 0))
			if quota > 0 {
				plan.allocateQuota(group, int64(quota), &applied)
				plan.repaidQuota += int64(quota)
			}
			cashNumerator = remaining
			if int64(quota) < groupQuota {
				break settlement
			}
		default:
			available, _ := cashNumerator.QuoRem(quoteQuota, 0)
			if available.IsZero() {
				break settlement
			}
			remaining, err := plan.applyCashToBill(bill, group, cashNumerator, quoteQuota, quoteFen, available)
			if err != nil {
				return nil, err
			}
			cashNumerator = remaining
		}
	}
	if cashReceipt {
		units, _ := cashNumerator.QuoRem(quoteFen, 0)
		quota, err := common.WalletQuotaFromDecimalStrict(units)
		if err != nil {
			return nil, err
		}
		plan.walletQuota = int64(quota)
		plan.walletFen = cashNumerator.DivRound(quoteQuota, 0).IntPart()
	}
	return plan, nil
}

func receiptProportionalFen(entry FundEntry, quota int64) int64 {
	return decimal.NewFromInt(entry.CashFen).Mul(decimal.NewFromInt(quota)).
		DivRound(decimal.NewFromInt(entry.QuotaDelta), 0).IntPart()
}

func (plan *customerBillCashPlan) applyQuota(bill CustomerBill, events []CustomerBillEvent, quota int64) error {
	portion := min(quota, plan.walletQuota)
	var applied *decimal.Decimal
	if bill.Id > 0 {
		rate, err := bill.currencyRate()
		if err != nil {
			return err
		}
		beforeOffset, afterOffset := decimal.Zero, decimal.Zero
		toApply := portion
		for _, event := range events {
			offset, err := event.cashRemainder()
			if err != nil {
				return err
			}
			beforeOffset = beforeOffset.Add(offset)
			used := min(toApply, event.RemainingQuota)
			if used < event.RemainingQuota {
				afterOffset = afterOffset.Add(offset)
			}
			toApply -= used
		}
		before := customerBillPayableFen(rate, quota, beforeOffset)
		after := customerBillPayableFen(rate, quota-portion, afterOffset)
		if delta := before.Sub(after); delta.BigInt().IsInt64() {
			applied = &delta
		}
	}
	plan.allocateQuota(events, portion, applied)
	plan.repaidQuota += portion
	plan.walletQuota -= portion
	return nil
}

func (plan *customerBillCashPlan) applyCashToBill(
	bill CustomerBill, events []CustomerBillEvent,
	numerator, quoteQuota, quoteFen, available decimal.Decimal,
) (decimal.Decimal, error) {
	rate, err := bill.currencyRate()
	if err != nil {
		return decimal.Zero, err
	}
	rateFen := rate.Shift(2)
	eventDue := make([]decimal.Decimal, len(events))
	total := decimal.Zero
	for i, event := range events {
		offset, err := event.cashRemainder()
		if err != nil {
			return decimal.Zero, err
		}
		eventDue[i] = rateFen.Mul(decimal.NewFromInt(event.RemainingQuota)).Add(offset)
		total = total.Add(eventDue[i])
	}
	due := decimal.Max(decimal.NewFromInt(1), total.Round(0))
	applied := decimal.Min(due, available)
	full := applied.Equal(due)
	cashLeft := applied
	for i, event := range events {
		if cashLeft.IsZero() && !full {
			break
		}
		fen := decimal.Min(eventDue[i], cashLeft)
		if full && i == len(events)-1 {
			// The last charge absorbs the statement rounding difference.
			fen = cashLeft
		}
		remaining := int64(0)
		offset := decimal.Zero
		if !full && fen.LessThan(eventDue[i]) {
			balance := eventDue[i].Sub(fen)
			whole, fraction := balance.QuoRem(rateFen, 0)
			if fraction.IsPositive() {
				whole = whole.Add(decimal.NewFromInt(1))
			}
			units, err := common.WalletQuotaFromDecimalStrict(whole)
			if err != nil {
				return decimal.Zero, err
			}
			remaining = int64(units)
			offset = balance.Sub(rateFen.Mul(whole))
		}
		remainingCash := numerator.Sub(fen.Mul(quoteQuota))
		beforeQuota, _ := numerator.QuoRem(quoteFen, 0)
		afterQuota, _ := remainingCash.QuoRem(quoteFen, 0)
		receiptQuota := beforeQuota.Sub(afterQuota).IntPart()
		postedFen := applied.Sub(cashLeft).Add(fen).Round(0).Sub(applied.Sub(cashLeft).Round(0)).IntPart()
		portion := event.RemainingQuota - remaining
		plan.addAllocation(event, CustomerBillAllocation{EventID: event.Id, Quota: portion,
			AppliedFen: &postedFen, ReceiptQuota: &receiptQuota, ReceiptFen: fen.String()})
		if remaining > 0 {
			if plan.eventOffsets == nil {
				plan.eventOffsets = make(map[int]string)
			}
			plan.eventOffsets[event.Id] = offset.String()
		}
		plan.repaidQuota += portion
		numerator = remainingCash
		cashLeft = cashLeft.Sub(fen)
	}
	return numerator, nil
}

func (batch *customerBillAllocationBatch) allocateQuota(events []CustomerBillEvent, quota int64, applied *decimal.Decimal) int64 {
	totalQuota := quota
	for _, event := range events {
		if quota == 0 {
			break
		}
		portion := min(quota, event.RemainingQuota)
		quota -= portion
		allocation := CustomerBillAllocation{EventID: event.Id, Quota: portion}
		if applied != nil {
			prior, current := totalQuota-quota-portion, totalQuota-quota
			fen := customerBillAllocationPortion(*applied, totalQuota, prior, current).IntPart()
			allocation.AppliedFen = &fen
		}
		batch.addAllocation(event, allocation)
	}
	return quota
}

func (batch *customerBillAllocationBatch) addAllocation(event CustomerBillEvent, allocation CustomerBillAllocation) {
	batch.allocations = append(batch.allocations, allocation)
	if allocation.Quota == event.RemainingQuota {
		batch.paidEvents = append(batch.paidEvents, event.Id)
	} else if allocation.Quota > 0 {
		if batch.remainders == nil {
			batch.remainders = make(map[int]int64)
		}
		batch.remainders[event.Id] = event.RemainingQuota - allocation.Quota
	}
}

// Difference of cumulative portions keeps split payments and reversals exact.
func customerBillAllocationPortion(amount decimal.Decimal, total, prior, current int64) decimal.Decimal {
	if total == 0 {
		return amount
	}
	divisor := decimal.NewFromInt(total)
	return amount.Mul(decimal.NewFromInt(current)).DivRound(divisor, 0).
		Sub(amount.Mul(decimal.NewFromInt(prior)).DivRound(divisor, 0))
}

func (batch *customerBillAllocationBatch) persist(tx *gorm.DB, fundEntryID int) error {
	for i := range batch.allocations {
		batch.allocations[i].FundEntryID = fundEntryID
	}
	if len(batch.allocations) > 0 {
		if err := tx.CreateInBatches(&batch.allocations, customerBillAllocationBatchSize).Error; err != nil {
			return err
		}
	}
	for ids := range slices.Chunk(batch.paidEvents, customerBillAllocationBatchSize) {
		if err := tx.Model(&CustomerBillEvent{}).Where("id IN ?", ids).UpdateColumn("remaining_quota", 0).Error; err != nil {
			return err
		}
	}
	for id, remaining := range batch.remainders {
		if err := tx.Model(&CustomerBillEvent{}).Where("id = ?", id).UpdateColumn("remaining_quota", remaining).Error; err != nil {
			return err
		}
	}
	for id, offset := range batch.eventOffsets {
		if err := tx.Model(&CustomerBillEvent{}).Where("id = ?", id).UpdateColumn("cash_remainder_fen", offset).Error; err != nil {
			return err
		}
	}
	return nil
}

func (allocation CustomerBillAllocation) refundableCash() (decimal.Decimal, decimal.Decimal, error) {
	original, err := decimal.NewFromString(allocation.ReceiptFen)
	if err != nil || allocation.ReturnedFen == "" {
		return original, decimal.Zero, err
	}
	returned, err := decimal.NewFromString(allocation.ReturnedFen)
	return original, returned, err
}

func (allocation CustomerBillAllocation) returnCash(tx *gorm.DB, original, prior, amount decimal.Decimal) (int64, error) {
	if amount.IsZero() {
		return 0, nil
	}
	returned := prior.Add(amount)
	entitlement := decimal.NewFromInt(*allocation.ReceiptQuota)
	wallet := entitlement.Mul(returned).DivRound(original, 0).
		Sub(entitlement.Mul(prior).DivRound(original, 0))
	if err := tx.Model(&allocation).UpdateColumn("returned_fen", returned.String()).Error; err != nil {
		return 0, err
	}
	return wallet.IntPart(), nil
}

// When a refund removes the remaining quota on a partially paid charge, it
// also returns the cash that was already applied to the final fraction.
func returnCustomerBillRemainder(tx *gorm.DB, charge CustomerBillEvent) (int64, error) {
	offset, err := charge.cashRemainder()
	if err != nil || !offset.IsNegative() {
		return 0, err
	}
	var allocations []CustomerBillAllocation
	if err := tx.Where("event_id = ? AND receipt_quota IS NOT NULL", charge.Id).Order("id DESC").Find(&allocations).Error; err != nil {
		return 0, err
	}
	pending := offset.Neg()
	var wallet int64
	for _, allocation := range allocations {
		original, returned, err := allocation.refundableCash()
		if err != nil {
			return 0, err
		}
		portioned := decimal.Min(original.Sub(returned), pending)
		restored, err := allocation.returnCash(tx, original, returned, portioned)
		if err != nil {
			return 0, err
		}
		wallet += restored
		if wallet > common.MaxWalletQuota {
			return 0, ErrWalletQuotaLimitExceeded
		}
		pending = pending.Sub(portioned)
		if pending.IsZero() {
			break
		}
	}
	if pending.IsPositive() {
		return 0, ErrCustomerBillBalance
	}
	return wallet, nil
}

// A refund restores the receipt's wallet entitlement for paid usage. Unpaid
// usage is reversed separately in quota. A cash payment smaller than one
// quota is returned when the remaining usage it was applied to is canceled.
func reverseCustomerBillCash(tx *gorm.DB, parent CustomerBillEvent, refunded, paid int64) (int64, error) {
	var allocations []CustomerBillAllocation
	if err := tx.Table("customer_bill_allocations AS a").Select("a.*").
		Joins("JOIN customer_bill_events AS e ON e.id = a.event_id").
		Where("e.user_id = ? AND (e.id = ? OR e.parent_id = ?)", parent.UserID, parent.Id, parent.Id).
		Where("a.receipt_quota IS NOT NULL AND (a.returned_quota IS NULL OR a.returned_quota < a.quota)").
		Order("a.id DESC").Scan(&allocations).Error; err != nil || len(allocations) == 0 {
		return 0, err
	}
	fullyRefunded := false
	if slices.ContainsFunc(allocations, func(allocation CustomerBillAllocation) bool { return allocation.Quota == 0 }) {
		var stillCharged int64
		if err := tx.Model(&CustomerBillEvent{}).Where("user_id = ? AND (id = ? OR parent_id = ?)", parent.UserID, parent.Id, parent.Id).
			Select("COALESCE(SUM(quota), 0)").Scan(&stillCharged).Error; err != nil {
			return 0, err
		}
		fullyRefunded = refunded >= stillCharged
	}
	var adjustment int64
	unreturnedByEvent := make(map[int]int64)
	for _, allocation := range allocations {
		unreturnedByEvent[allocation.EventID] += allocation.Quota
		if allocation.ReturnedQuota != nil {
			unreturnedByEvent[allocation.EventID] -= *allocation.ReturnedQuota
		}
	}
	refundedByEvent := make(map[int]bool)
	for _, allocation := range allocations {
		var prior int64
		if allocation.ReturnedQuota != nil {
			prior = *allocation.ReturnedQuota
		}
		portion := min(paid, allocation.Quota-prior)
		if portion == 0 {
			continue
		}
		returned := prior + portion
		original, priorCash, err := allocation.refundableCash()
		if err != nil {
			return 0, err
		}
		availableCash := original.Sub(priorCash)
		cash := availableCash
		if returned < allocation.Quota {
			cash = decimal.Min(availableCash, availableCash.Mul(decimal.NewFromInt(portion)).
				DivRound(decimal.NewFromInt(allocation.Quota-prior), 48))
		}
		restored, err := allocation.returnCash(tx, original, priorCash, cash)
		if err != nil {
			return 0, err
		}
		adjustment += restored - portion
		if adjustment > common.MaxWalletQuota || adjustment < -common.MaxWalletQuota {
			return 0, ErrWalletQuotaLimitExceeded
		}
		if err := tx.Model(&allocation).UpdateColumn("returned_quota", returned).Error; err != nil {
			return 0, err
		}
		paid -= portion
		unreturnedByEvent[allocation.EventID] -= portion
		refundedByEvent[allocation.EventID] = true
	}
	for _, allocation := range allocations {
		if allocation.Quota != 0 || (!fullyRefunded && (!refundedByEvent[allocation.EventID] || unreturnedByEvent[allocation.EventID] > 0)) {
			continue
		}
		original, priorCash, err := allocation.refundableCash()
		if err != nil {
			return 0, err
		}
		restored, err := allocation.returnCash(tx, original, priorCash, original.Sub(priorCash))
		if err != nil {
			return 0, err
		}
		adjustment += restored
		if adjustment > common.MaxWalletQuota {
			return 0, ErrWalletQuotaLimitExceeded
		}
		if err := tx.Model(&allocation).UpdateColumn("returned_quota", 0).Error; err != nil {
			return 0, err
		}
	}
	return adjustment, nil
}
