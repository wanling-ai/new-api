package model

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// FundEntry and ApplyCashInflowTx are ported from reputationly/new-api
// (2ecab3a74, cb4ae28a6, 2f994da16). QuotaDelta is in gateway quota units.
// CashFen records the CNY amount in fen when the order supplies it.
type FundEntry struct {
	Id                        int    `json:"id"`
	UserId                    int    `json:"user_id" gorm:"index;index:idx_fund_bill_pending,priority:2"`
	CreatedAt                 int64  `json:"created_at" gorm:"bigint;index"`
	Account                   string `json:"account" gorm:"type:varchar(16);index"`
	Kind                      string `json:"kind" gorm:"type:varchar(24);index"`
	QuotaDelta                int64  `json:"quota_delta" gorm:"bigint"`
	CashFen                   int64  `json:"cash_fen" gorm:"bigint"`
	Source                    string `json:"source" gorm:"type:varchar(32);index"`
	RefType                   string `json:"ref_type" gorm:"type:varchar(24);not null;uniqueIndex:idx_fund_entry_ref,priority:1"`
	RefId                     string `json:"ref_id" gorm:"type:varchar(64);not null;uniqueIndex:idx_fund_entry_ref,priority:2"`
	ReceiptID                 *int   `json:"-"`
	ReceiptCashFen            *int64 `json:"-"`
	BillCashPending           bool   `json:"-" gorm:"not null;default:false;index:idx_fund_bill_pending,priority:1"`
	BillCashEventCutoff       *int   `json:"-"`
	CreditAttributionComplete bool   `json:"-" gorm:"not null;default:false"`
	OperatorId                int    `json:"operator_id" gorm:"index"`
	Remark                    string `json:"remark" gorm:"type:varchar(255)"`
}

const (
	FundAccountCash     = "cash"
	FundAccountCredit   = "credit"
	FundKindPrepay      = "prepay"
	FundKindARSettle    = "ar_settle"
	FundSourceOnlinePay = "online_pay"
	FundSourceAdminCash = "admin_cash"
	FundRefTopUp        = "topup"
	FundRefAdminOp      = "admin_op"
)

var ErrPaymentReferenceRecorded = errors.New("payment reference already recorded")

type CashInflowResult struct {
	CreditRepaid int64
	WalletAdded  int64
}

func RecordAdminCashPrepay(entry FundEntry, operatorRole int) (int64, error) {
	result, err := RecordAdminCashPayment(entry, operatorRole)
	return result.CreditRepaid, err
}

// The payment reference identifies one receipt across all customer accounts.
func RecordAdminCashPayment(entry FundEntry, operatorRole int) (CashInflowResult, error) {
	digest := sha256.Sum256([]byte(strings.ToUpper(entry.RefId)))
	entry.RefId = fmt.Sprintf("%x", digest[:30])
	entry.RefType = FundRefAdminOp
	entry.Source = FundSourceAdminCash

	var result CashInflowResult
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = applyCashInflowTx(tx, entry, nil, &operatorRole)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrUserQuotaPermission) {
			return CashInflowResult{}, err
		}
		// The unique index is the final guard when operators submit the same
		// receipt concurrently, including for different customer accounts.
		var existing FundEntry
		if DB.Select("id").Where("ref_type = ? AND ref_id = ?", entry.RefType, entry.RefId).Take(&existing).Error == nil {
			return CashInflowResult{}, ErrPaymentReferenceRecorded
		}
		return CashInflowResult{}, err
	}
	syncWalletAfterAccountCommit(entry.UserId, int(result.WalletAdded), "offline payment")
	return result, nil
}

// TopUp.TradeNo can hold 255 characters. The upstream ledger key allows 64,
// including the suffix of a repayment entry.
func fundEntryRef(ref, suffix string) string {
	if utf8.RuneCountInString(ref) > 64-len(suffix) {
		digest := sha256.Sum256([]byte(ref))
		ref = fmt.Sprintf("%x", digest[:30])
	}
	return ref + suffix
}

// ApplyCashInflowTx repays outstanding credit, then adds any remainder to the
// wallet. The caller locks the pending order and commits its status, both fund
// entries and the user balances in the same transaction.
func applyCashInflowTx(tx *gorm.DB, entry FundEntry, userUpdates map[string]any, operatorRole *int) (CashInflowResult, error) {
	if entry.QuotaDelta <= 0 || entry.QuotaDelta > common.MaxWalletQuota || entry.CashFen < 0 {
		return CashInflowResult{}, ErrInvalidTopUpQuota
	}
	if entry.RefType == "" || entry.RefId == "" {
		return CashInflowResult{}, errors.New("missing cash inflow reference")
	}
	lockedUser, err := creditUserForUpdate(tx, entry.UserId)
	if err != nil {
		return CashInflowResult{}, err
	}
	var user User
	if err := lockForUpdate(lockedUser).Select("id", "quota", "credit_used", "credit_settled", "role", "wallet_reserved_quota", "customer_billing_started_at").Take(&user).Error; err != nil {
		return CashInflowResult{}, err
	}
	if operatorRole != nil && *operatorRole != common.RoleRootUser && *operatorRole <= user.Role {
		return CashInflowResult{}, ErrUserQuotaPermission
	}
	if entry.CreatedAt == 0 {
		entry.CreatedAt = common.GetTimestamp()
	}
	if user.CustomerBillingStartedAt > 0 {
		// Historical receipts may have been posted before their applications.
		err := tx.Transaction(func(tx *gorm.DB) error {
			return reconcileCustomerCreditAttribution(tx, user, false)
		})
		if err != nil && !errors.Is(err, ErrCustomerBillBalance) {
			return CashInflowResult{}, err
		}
	}
	settled := min(entry.QuotaDelta, int64(max(user.CreditUsed, 0)))
	trackCredit := user.CustomerBillingStartedAt > 0
	if trackCredit && settled > 0 {
		tracked, err := customerBillUnpaidCredit(tx, user.Id)
		if err != nil {
			return CashInflowResult{}, err
		}
		// A receipt still posts to the account if old usage details are missing.
		// Finish tracking the credit repayment when the usage is recovered.
		trackCredit = tracked == int64(user.CreditUsed)
	}
	prepay := entry
	prepay.Account, prepay.Kind = FundAccountCash, FundKindPrepay
	prepay.RefId = fundEntryRef(entry.RefId, "")
	receivedFen := entry.CashFen
	prepay.ReceiptCashFen = &receivedFen
	prepay.BillCashPending = user.CustomerBillingStartedAt > 0 && receivedFen > 0
	if prepay.BillCashPending && trackCredit {
		var cutoff int
		err := tx.Transaction(func(tx *gorm.DB) error {
			return tx.Model(&CustomerBillEvent{}).Where("user_id = ?", user.Id).
				Select("COALESCE(MAX(id), 0)").Scan(&cutoff).Error
		})
		if err == nil {
			prepay.BillCashEventCutoff = &cutoff
		} else {
			common.SysError(fmt.Sprintf("failed to record bill receipt usage cutoff for user %d: %v", user.Id, err))
		}
	}
	prepay.QuotaDelta -= settled
	prepay.CashFen -= receiptProportionalFen(entry, settled)
	if int64(user.Quota) > common.MaxWalletQuota-prepay.QuotaDelta || int64(user.CreditSettled) > math.MaxInt64-settled {
		return CashInflowResult{}, ErrTopUpQuotaLimitExceeded
	}
	// A completed order returns before entering this function. A conflicting
	// ledger entry on a still-pending order must roll back the order, on every
	// dialect (MySQL's affected-row counts vary with clientFoundRows).
	if err := tx.Create(&prepay).Error; err != nil {
		return CashInflowResult{}, err
	}
	settledFen := entry.CashFen - prepay.CashFen
	if settled > 0 || settledFen > 0 {
		entry.Account, entry.Kind = FundAccountCredit, FundKindARSettle
		entry.QuotaDelta, entry.CashFen = -settled, settledFen
		entry.RefId = fundEntryRef(entry.RefId, ":ar")
		entry.ReceiptID = &prepay.Id
		entry.CreditAttributionComplete = trackCredit
		if err := tx.Create(&entry).Error; err != nil {
			return CashInflowResult{}, err
		}
	}
	if trackCredit {
		if _, err := applyCustomerCreditRepayment(tx, user.Id, settled, 0); err != nil {
			return CashInflowResult{}, err
		}
	}

	result := CashInflowResult{CreditRepaid: settled, WalletAdded: prepay.QuotaDelta}
	if settled == 0 && prepay.QuotaDelta == 0 && len(userUpdates) == 0 {
		return result, nil
	}
	updates := make(map[string]any, len(userUpdates)+3)
	maps.Copy(updates, userUpdates)
	updates["quota"] = gorm.Expr("quota + ?", prepay.QuotaDelta)
	updates["credit_used"] = gorm.Expr("credit_used - ?", settled)
	updates["credit_settled"] = gorm.Expr("credit_settled + ?", settled)
	update := tx.Model(&User{}).Where("id = ? AND quota <= ?", entry.UserId, common.MaxWalletQuota-prepay.QuotaDelta)
	if settled > 0 {
		update = update.Where("credit_used >= ?", settled)
	}
	res := update.Updates(updates)
	if res.Error != nil {
		return CashInflowResult{}, res.Error
	}
	if res.RowsAffected != 1 {
		return CashInflowResult{}, errors.New("cash inflow balance changed")
	}
	return result, nil
}
