package model

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedCreditUser(t *testing.T, id int, limit, used, settled int) {
	t.Helper()
	require.NoError(t, DB.Create(&User{
		Id: id, Username: "cr_" + string(rune('a'+id%26)) + string(rune('0'+id%10)),
		Role: 1, Status: 1,
		CreditLimit: limit, CreditUsed: used, CreditSettled: settled,
	}).Error)
}

func TestSetUserCreditLimit(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 601, 0, 0, 0)

	require.NoError(t, SetUserCreditLimit(601, 100000))
	limit, used, _, err := creditStateForTest(601)
	require.NoError(t, err)
	require.EqualValues(t, int64(100000), limit)
	require.EqualValues(t, int64(0), used)
}

// 调低上限到已用未结之下必须被拒。运营侧已有一道检查，这里守的是并发窗口：
// 一个管理员正在调低上限、同时客户的消费把 credit_used 推高。
func TestSetUserCreditLimit_RejectsBelowUsed(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 602, 100000, 80000, 0)

	err := SetUserCreditLimit(602, 50000)
	require.ErrorIs(t, err, ErrCreditLimitBelowUsed)

	limit, used, _, err := creditStateForTest(602)
	require.NoError(t, err)
	require.EqualValues(t, int64(100000), limit, "被拒后上限不得变动")
	require.EqualValues(t, int64(80000), used)

	// 恰好等于已用未结是允许的：额度用尽但不违反不变量
	require.NoError(t, SetUserCreditLimit(602, 80000))
}

func TestSetUserCreditLimitAccountsForReservations(t *testing.T) {
	truncateTables(t)
	const id, used, pending = 641, 3000, 2000
	seedCreditUser(t, id, 10000, used, 0)
	ok, err := TryReserveUserQuota(id, pending)
	require.NoError(t, err)
	require.True(t, ok)
	require.ErrorIs(t, SetUserCreditLimit(id, 4999), ErrCreditLimitBelowUsed)
	require.NoError(t, SetUserCreditLimit(id, used+pending))
	credit, err := SettleWalletQuota(id, pending, pending)
	require.NoError(t, err)
	require.Equal(t, pending, credit)
	require.ErrorIs(t, SetUserCreditLimit(id, 0), ErrCreditLimitBelowUsed)
	payCreditForTest(t, id, used+pending)
	require.NoError(t, SetUserCreditLimit(id, 0))
	balance, err := GetUserCreditBalance(id)
	require.NoError(t, err)
	require.Zero(t, balance.CreditLimit)
	require.Zero(t, balance.CreditUsed)
	require.Zero(t, balance.Quota)
}

func TestCreditSettlementCapsAtRemainingCredit(t *testing.T) {
	truncateTables(t)
	const id = 626
	seedCreditUser(t, id, 5000, 3000, 0)
	ok, err := TryReserveUserQuota(id, 2000)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = SettleWalletQuota(id, 2000, 4000)
	require.ErrorIs(t, err, ErrLegacyQuotaInsufficient)
	posted, err := SettleDeliveredWallet(id, 2000, 4000, nil)
	require.Equal(t, 2000, posted.Uncollected)
	credit := posted.Credit
	require.NoError(t, err)
	require.Equal(t, 2000, credit)
	balance, err := GetUserCreditBalance(id)
	require.NoError(t, err)
	require.Equal(t, 5000, balance.CreditUsed)
	require.Zero(t, balance.Quota)
	ok, err = TryReserveUserQuota(id, 1)
	require.NoError(t, err)
	require.False(t, ok)

	payCreditForTest(t, id, 5000)
	balance, err = GetUserCreditBalance(id)
	require.NoError(t, err)
	require.Zero(t, balance.Quota)
	require.Zero(t, balance.CreditUsed)
	require.Equal(t, 5000, balance.CreditSettled)
}

// 退款冲销欠款，不是退成现金。
//
// 这是套利通道的堵口：0 余额的授信客户走信用消费后任务失败，若全额退进钱包，
// 他就凭空得到一笔可用真钱而欠款一分不减。
func TestReduceUserCreditUsed(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 626, 100000, 3000, 0)

	reduced, err := RefundWalletCredit(626, 1200, 1200)
	require.NoError(t, err)
	require.EqualValues(t, int64(1200), reduced)

	limit, used, settled, err := creditStateForTest(626)
	require.NoError(t, err)
	require.EqualValues(t, int64(1800), used)
	require.EqualValues(t, int64(0), settled,
		"冲销不是回款：不得累加 CreditSettled，否则「累计已回款」虚高、对账看到不存在的回款")
	require.EqualValues(t, int64(100000), limit)
}

func TestReduceUserCreditUsed_CapsAtOutstandingDebt(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 627, 100000, 500, 0)

	reduced, err := RefundWalletCredit(627, 2000, 2000)
	require.NoError(t, err, "退款主流程不该因此中断")
	require.EqualValues(t, int64(500), reduced)

	_, used, _, err := creditStateForTest(627)
	require.NoError(t, err)
	require.Zero(t, used, "多退的部分不会把应收做成负数")

	reduced, err = RefundWalletCredit(627, 2000, 2000)
	require.NoError(t, err)
	require.Zero(t, reduced)
}

func TestReduceUserCreditUsed_ConcurrentRefunds(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 628, 100000, 500, 0)

	type result struct {
		amount int
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			amount, err := RefundWalletCredit(628, 400, 400)
			results <- result{amount, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.ElementsMatch(t, []int{400, 100}, []int{first.amount, second.amount})
	_, used, _, err := creditStateForTest(628)
	require.NoError(t, err)
	require.Zero(t, used)
}

func TestReduceUserCreditUsed_ConcurrentSQLiteConnections(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "credit.db")+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	oldDB := DB
	DB = db
	t.Cleanup(func() {
		DB = oldDB
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&User{}))
	const uid = 629
	seedCreditUser(t, uid, 100000, 2500, 0)

	type result struct {
		amount int
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 8)
	for range cap(results) {
		go func() {
			<-start
			amount, err := RefundWalletCredit(uid, 400, 400)
			results <- result{amount, err}
		}()
	}
	close(start)
	var amounts []int
	for range cap(results) {
		refund := <-results
		assert.NoError(t, refund.err)
		amounts = append(amounts, refund.amount)
	}
	require.ElementsMatch(t, []int{400, 400, 400, 400, 400, 400, 100, 0}, amounts)
	_, used, _, err := creditStateForTest(uid)
	require.NoError(t, err)
	require.Zero(t, used)
}

// 授信感知的条件扣减：允许透支，但透支后的负余额不得超过可用授信。
// 这是授信上限在扣费侧的唯一执行点——写在 WHERE 里，并发下也越不过去。
func TestChargeLegacyWallet_ConcurrentChargesRespectCreditLimit(t *testing.T) {
	truncateTables(t)
	const id = 646
	seedCreditUser(t, id, 5000, 0, 0)

	type result struct {
		credit int
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			credit, err := ChargeLegacyWallet(id, 3000)
			results <- result{credit: credit, err: err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	require.NoError(t, first.err)
	require.EqualValues(t, 3000, first.credit)
	require.ErrorIs(t, second.err, ErrLegacyQuotaInsufficient)
	require.Zero(t, second.credit)
	credit, err := ChargeLegacyWallet(id, 2000)
	require.NoError(t, err)
	require.EqualValues(t, 2000, credit)
	var user User
	require.NoError(t, DB.First(&user, id).Error)
	require.Zero(t, user.Quota)
	require.EqualValues(t, 5000, user.CreditUsed)
}

func TestChargeLegacyWallet_CountsPendingOverdraft(t *testing.T) {
	truncateTables(t)
	const id = 647
	seedCreditUser(t, id, 5000, 2000, 0)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", id).Update("quota", -1000).Error)
	credit, err := ChargeLegacyWallet(id, 2001)
	require.ErrorIs(t, err, ErrLegacyQuotaInsufficient)
	require.Zero(t, credit)
	var user User
	require.NoError(t, DB.First(&user, id).Error)
	require.EqualValues(t, -1000, user.Quota)
	require.EqualValues(t, 2000, user.CreditUsed)
}

func TestChargeLegacyWallet_PostsPrepaidQuotaImmediately(t *testing.T) {
	wasEnabled := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() {
		batchUpdate()
		common.BatchUpdateEnabled = wasEnabled
	})
	for _, tc := range []struct {
		name   string
		id     int
		charge func(int, int) (int, error)
	}{
		{"regular", 648, ChargeLegacyWallet},
		{"forced", 649, ChargeLegacyWalletForced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			id := tc.id
			seedCreditUser(t, id, 0, 0, 0)
			require.NoError(t, IncreaseUserQuota(id, 3000, false))
			credit, err := tc.charge(id, 2500)
			require.NoError(t, err)
			require.Zero(t, credit)
			quota, err := GetUserQuota(id, true)
			require.NoError(t, err)
			require.EqualValues(t, 500, quota)
			available, err := GetLegacyWalletAvailableQuota(id)
			require.NoError(t, err)
			require.EqualValues(t, quota, available)
		})
	}
}

func TestReserveWalletSharesCashAndRemainingCredit(t *testing.T) {
	truncateTables(t)
	const id = 631
	seedCreditUser(t, id, 5000, 1000, 0)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", id).Update("quota", 1000).Error)

	ok, err := TryReserveUserQuota(id, 4000)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = TryReserveUserQuota(id, 1001)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = TryReserveUserQuota(id, 1000)
	require.NoError(t, err)
	require.True(t, ok)

	balance, err := GetUserCreditBalance(id)
	require.NoError(t, err)
	require.Equal(t, -4000, balance.Quota)
	require.Equal(t, 1000, balance.CreditUsed)
	require.Zero(t, balance.AvailableWalletQuota())

	credit, err := SettleWalletQuota(id, 4000, 2000)
	require.NoError(t, err)
	require.Equal(t, 1000, credit)
	credit, err = SettleWalletQuota(id, 1000, 0)
	require.NoError(t, err)
	require.Zero(t, credit)
	balance, err = GetUserCreditBalance(id)
	require.NoError(t, err)
	require.Zero(t, balance.Quota)
	require.Equal(t, 2000, balance.CreditUsed)
	require.Equal(t, 3000, balance.AvailableWalletQuota())
}

func TestCreditWalletSettlementUsesCommittedCashWithOverlappingReservations(t *testing.T) {
	testCustomerBillCurrency(t, 9, 500_000)
	issueAt := CustomerBillMonthStart(time.Now())
	occurredAt := issueAt.AddDate(0, -1, 0).Unix()
	const reservation = 102_240

	for _, tc := range []struct {
		name      string
		actual    [2]int
		credit    [2]int
		wallet    int
		shortfall int
		due       string
	}{
		{name: "success before refund", actual: [2]int{88_000, 0}, wallet: 12_000, due: "0.00"},
		{name: "refund before success", actual: [2]int{0, 88_000}, wallet: 12_000, due: "0.00"},
		{name: "both succeed", actual: [2]int{88_000, 88_000}, credit: [2]int{0, 76_000}, due: "1.37"},
		{name: "delivered charge exceeds available funds", actual: [2]int{280_000, 0}, credit: [2]int{47_760, 0}, shortfall: 132_240, due: "0.86"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			const id = 632
			seedCreditUser(t, id, 150_000, 0, 0)
			require.NoError(t, IncreaseUserQuota(id, 100_000, true))
			startCustomerBillingForTest(t, id, occurredAt)
			for range 2 {
				ok, err := TryReserveUserQuota(id, reservation)
				require.NoError(t, err)
				require.True(t, ok)
			}
			for i, actual := range tc.actual {
				var usage []CustomerBillUsage
				if actual > 0 {
					usage = []CustomerBillUsage{{Reference: fmt.Sprintf("overlap-%d", i), OccurredAt: occurredAt}}
				}
				posted, err := SettleDeliveredWallet(id, reservation, actual, nil, usage...)
				credit := posted.Credit
				if i == 0 {
					require.Equal(t, tc.shortfall, posted.Uncollected)
				}
				require.NoError(t, err)
				require.Equal(t, tc.credit[i], credit)
			}
			var user User
			require.NoError(t, DB.First(&user, id).Error)
			require.Equal(t, tc.wallet, user.Quota)
			require.Equal(t, tc.credit[0]+tc.credit[1], user.CreditUsed)
			require.Zero(t, user.WalletReservedQuota)

			issued, err := issueNextMonthlyCustomerBill(t.Context(), id, issueAt)
			require.NoError(t, err)
			require.True(t, issued)
			page, err := ListCustomerBills(id, 10, 0)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			bill := page.Items[0]
			require.EqualValues(t, tc.actual[0]+tc.actual[1]-tc.shortfall, bill.Totals.Quota)
			require.EqualValues(t, user.CreditUsed, bill.Totals.CreditQuota)
			require.Zero(t, bill.Totals.WalletDebtQuota)
			require.Equal(t, tc.due, bill.OutstandingCNY)
		})
	}
}

// A refund cancels the account's current debt, up to the original credit share.
func TestUserCreditRefundAfterRepaymentAndNewCharge(t *testing.T) {
	truncateTables(t)
	const id = 9711
	seedCreditUser(t, id, 100, 0, 0)
	charge, err := ChargeLegacyWallet(id, 30)
	require.NoError(t, err)
	require.Equal(t, 30, charge)
	payCreditForTest(t, id, 30)
	next, err := ChargeLegacyWallet(id, 10)
	require.NoError(t, err)
	require.Equal(t, 10, next)
	reversed, err := RefundWalletCredit(id, 30, charge)
	require.NoError(t, err)
	require.Equal(t, 10, reversed)
	balance, err := GetUserCreditBalance(id)
	require.NoError(t, err)
	require.Equal(t, 20, balance.Quota)
	require.Zero(t, balance.CreditUsed)
	require.Equal(t, 30, balance.CreditSettled)
}

func creditStateForTest(id int) (limit, used, settled int, err error) {
	u, err := GetUserCreditBalance(id)
	return u.CreditLimit, u.CreditUsed, u.CreditSettled, err
}
func payCreditForTest(t *testing.T, id, amount int) {
	t.Helper()
	order := TopUp{UserId: id, TradeNo: t.Name(), Amount: int64(amount), PaymentMethod: PaymentMethodCreem, PaymentProvider: PaymentProviderCreem, Status: common.TopUpStatusPending}
	require.NoError(t, order.Insert())
	require.NoError(t, ManualCompleteTopUp(order.TradeNo, ""))
}

func TestGrantUsesCommittedPrepaidBalance(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	u := createReserveTestUser(t, 100)
	ok, err := TryReserveUserQuota(u.Id, 60)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 40, getUserQuotaFromDB(t, u.Id))
	require.NoError(t, SetUserCreditLimit(u.Id, 50))
	ok, err = TryReserveUserQuota(u.Id, 91)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = TryReserveUserQuota(u.Id, 90)
	require.NoError(t, err)
	require.True(t, ok)
}
