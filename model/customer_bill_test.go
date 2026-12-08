package model

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	commonRelay "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestCustomerBillFreezesModelTotalsAndAppliesPartialCashInflow(t *testing.T) {
	testCustomerBillCurrency(t, 1, 1)
	truncateTables(t)
	user := createReserveTestUser(t, 30)
	require.NoError(t, DB.Model(&user).Updates(map[string]any{"credit_limit": 500, "credit_used": 10}).Error)
	start := time.Now().Add(-48 * time.Hour).Unix()
	end := start + 24*3600
	startCustomerBillingForTest(t, user.Id, start)
	credit, err := SettleWalletQuota(user.Id, 0, 70, CustomerBillUsage{
		Reference: "request-1", ModelName: "model-a", TokenID: 11, InputTokens: 5, OutputTokens: 3, OccurredAt: start,
	})
	require.NoError(t, err)
	require.Equal(t, 40, credit)
	credit, err = SettleWalletQuota(user.Id, 0, 30, CustomerBillUsage{
		Reference: "request-2", ModelName: "model-a", TokenID: 12, InputTokens: 9, OutputTokens: 2, OccurredAt: end - 1,
	})
	require.NoError(t, err)
	require.Equal(t, 30, credit)
	_, err = SettleWalletQuota(user.Id, 0, 7, CustomerBillUsage{
		Reference: "request-next-day", ModelName: "model-b", OccurredAt: end,
	})
	require.NoError(t, err)

	period := CustomerBillPeriod{Start: start, End: end, Due: end + 30*86400}
	draft, err := PreviewCustomerBill(user.Id, period)
	require.NoError(t, err)
	require.Len(t, draft.Lines, 1)
	require.Equal(t, "model-a", draft.Lines[0].ModelName)
	require.EqualValues(t, 2, draft.Lines[0].Requests)
	require.EqualValues(t, 14, draft.Lines[0].InputTokens)
	require.EqualValues(t, 5, draft.Lines[0].OutputTokens)
	require.EqualValues(t, 100, draft.Totals.Quota)
	require.EqualValues(t, 70, draft.Totals.CreditQuota)
	require.EqualValues(t, 10, draft.HistoricalOutstandingQuota)

	issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	issueMonth := time.Unix(issued.IssuedAt, 0).In(customerBillTimezone).Format("200601")
	require.Regexp(t, "^wanling-"+issueMonth+"-[0-9a-f]{12}$", issued.Number)
	require.EqualValues(t, 70, issued.OriginalDueQuota)
	_, err = IssueCustomerBill(user.Id, common.RoleRootUser, 1, CustomerBillPeriod{Start: start + 1, End: end, Due: period.Due})
	require.ErrorIs(t, err, ErrCustomerBillOverlap)

	receipt := FundEntry{UserId: user.Id, RefId: "statement-test-payment", QuotaDelta: 30, CashFen: 3000}
	_, err = RecordAdminCashPrepay(receipt, common.RoleRootUser)
	require.NoError(t, err)
	_, err = RecordAdminCashPrepay(receipt, common.RoleRootUser)
	require.ErrorIs(t, err, ErrPaymentReferenceRecorded)
	view, err := GetCustomerBill(user.Id, issued.Id)
	require.NoError(t, err)
	require.EqualValues(t, 70, view.OriginalDueQuota)
	require.EqualValues(t, 20, view.RepaidQuota)
	require.EqualValues(t, 50, view.OutstandingQuota)
	require.EqualValues(t, 0, view.HistoricalOutstandingQuota)
	require.Len(t, view.Payments, 1)
	var updated User
	require.NoError(t, DB.First(&updated, user.Id).Error)
	require.Equal(t, 57, updated.CreditUsed)
}

func TestCustomerBillRefundReturnsRepaidTaskToWalletWithoutReducingOtherDebt(t *testing.T) {
	truncateTables(t)
	user := createReserveTestUser(t, 0)
	require.NoError(t, SetUserCreditLimit(user.Id, 500))
	task := Task{UserId: user.Id, TaskID: "customer-bill-video", Quota: 60, Status: TaskStatusSubmitted,
		Properties: Properties{OriginModelName: "video-model"}}
	require.NoError(t, task.InsertWithWalletSettlement(t.Context(), 0, 0, ""))
	_, err := SettleWalletQuota(user.Id, 0, 40, CustomerBillUsage{Reference: "other-charge", ModelName: "text-model"})
	require.NoError(t, err)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: "paid-video", QuotaDelta: 60, CashFen: 6000}, common.RoleRootUser)
	require.NoError(t, err)
	won, _, err := task.RefundWalletQuota(60)
	require.NoError(t, err)
	require.True(t, won)
	var updated User
	require.NoError(t, DB.First(&updated, user.Id).Error)
	require.Equal(t, 40, updated.CreditUsed)
	require.Equal(t, 60, updated.Quota)
	var events []CustomerBillEvent
	require.NoError(t, DB.Where("user_id = ? AND model_name = ?", user.Id, "video-model").Order("id").Find(&events).Error)
	require.Len(t, events, 2)
	require.EqualValues(t, events[0].Id, events[1].ParentID)
	require.EqualValues(t, -60, events[1].Quota)
	require.Zero(t, events[1].Requests)
}

func TestCustomerBillRefundReversesBothHistoricalAndNewTaskCharges(t *testing.T) {
	truncateTables(t)
	user := createReserveTestUser(t, 0)
	require.NoError(t, DB.Model(&user).Updates(map[string]any{"credit_limit": 500, "credit_used": 100}).Error)
	task := Task{UserId: user.Id, TaskID: "historical-video", Quota: 100, Status: TaskStatusSubmitted,
		Properties: Properties{OriginModelName: "video-model"}, PrivateData: TaskPrivateData{CreditConsumed: 100}}
	require.NoError(t, task.Insert())
	require.NoError(t, SetUserCreditLimit(user.Id, 500))
	won, _, err := task.ChargeWalletAdjustment(40)
	require.NoError(t, err)
	require.True(t, won)
	won, _, err = task.RefundWalletQuota(140)
	require.NoError(t, err)
	require.True(t, won)
	var updated User
	require.NoError(t, DB.First(&updated, user.Id).Error)
	require.Zero(t, updated.CreditUsed)
	require.Zero(t, updated.Quota)
	var periodAmount, balance int64
	require.NoError(t, DB.Model(&CustomerBillEvent{}).Where("user_id = ? AND period_at > 0", user.Id).Select("SUM(quota)").Scan(&periodAmount).Error)
	require.NoError(t, DB.Model(&CustomerBillEvent{}).Where("user_id = ?", user.Id).Select("SUM(remaining_quota)").Scan(&balance).Error)
	require.Zero(t, periodAmount)
	require.Zero(t, balance)
}

func TestCustomerBillUsesCompletedTaskDurationOnce(t *testing.T) {
	truncateTables(t)
	user := createReserveTestUser(t, 100)
	require.NoError(t, SetUserCreditLimit(user.Id, 500))
	task := Task{UserId: user.Id, TaskID: "video-duration", Quota: 20, Status: TaskStatusSubmitted,
		Properties: Properties{OriginModelName: "video-model"}, PrivateData: TaskPrivateData{BillingContext: &TaskBillingContext{OtherRatios: map[string]float64{"seconds": 8}}}}
	require.NoError(t, task.InsertWithWalletSettlement(t.Context(), 0, 0, ""))
	task.Status = TaskStatusSuccess
	completed := &commonRelay.TaskInfo{UsageFacts: map[string]any{"seconds": 5}}
	won, err := task.UpdateWithCustomerBillUsage(TaskStatusSubmitted, completed)
	require.NoError(t, err)
	require.True(t, won)
	won, err = task.UpdateWithCustomerBillUsage(TaskStatusSubmitted, completed)
	require.NoError(t, err)
	require.False(t, won)
	var seconds, requests int64
	query := DB.Model(&CustomerBillEvent{}).Where("user_id = ?", user.Id)
	require.NoError(t, query.Select("SUM(seconds)").Scan(&seconds).Error)
	require.NoError(t, query.Select("SUM(requests)").Scan(&requests).Error)
	require.EqualValues(t, 5, seconds)
	require.EqualValues(t, 1, requests)
}

func TestCustomerBillDoesNotCountProviderCreditUnitsAsTokens(t *testing.T) {
	truncateTables(t)
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, SetUserCreditLimit(user.Id, 500))
	for _, fixture := range []struct {
		name   string
		result commonRelay.TaskInfo
		output int64
	}{
		{name: "provider-credit", result: commonRelay.TaskInfo{CompletionTokens: 2, TotalTokens: 2, UsageFacts: map[string]any{"units": 1.5}}},
		{name: "real-tokens", result: commonRelay.TaskInfo{CompletionTokens: 2, TotalTokens: 3}, output: 2},
	} {
		task := Task{UserId: user.Id, TaskID: fixture.name, Quota: 10, Status: TaskStatusSubmitted, Properties: Properties{OriginModelName: fixture.name}}
		require.NoError(t, task.InsertWithWalletSettlement(t.Context(), 0, 0, ""))
		task.Status = TaskStatusSuccess
		won, err := task.UpdateWithCustomerBillUsage(TaskStatusSubmitted, &fixture.result)
		require.NoError(t, err)
		require.True(t, won)
		var output int64
		require.NoError(t, DB.Model(&CustomerBillEvent{}).Where("user_id = ? AND model_name = ?", user.Id, fixture.name).
			Select("SUM(output_tokens)").Scan(&output).Error)
		require.Equal(t, fixture.output, output, fixture.name)
	}
}

func TestFreeWalletSettlementSkipsWritesWithoutCustomerBilling(t *testing.T) {
	truncateTables(t)
	user := createReserveTestUser(t, 100)
	require.NoError(t, DB.Exec(`CREATE TRIGGER reject_free_wallet_write BEFORE UPDATE ON users
		BEGIN SELECT RAISE(ABORT, 'free request must not write the wallet'); END`).Error)
	t.Cleanup(func() { require.NoError(t, DB.Exec("DROP TRIGGER reject_free_wallet_write").Error) })
	credit, err := SettleWalletQuota(user.Id, 0, 0, CustomerBillUsage{Reference: "free", InputTokens: 10})
	require.NoError(t, err)
	require.Zero(t, credit)
}

func TestCustomerBillDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			testCustomerBillCurrency(t, 1, 1)
			var driver gorm.Dialector
			switch dialect {
			case common.DatabaseTypeSQLite:
				driver = sqlite.Open(":memory:")
			case common.DatabaseTypeMySQL:
				dsn := os.Getenv("TEST_CUSTOMER_BILL_MYSQL_DSN")
				if dsn == "" {
					t.Skip("configure an isolated TEST_CUSTOMER_BILL_MYSQL_DSN")
				}
				driver = mysql.Open(dsn)
			case common.DatabaseTypePostgreSQL:
				dsn := os.Getenv("TEST_CUSTOMER_BILL_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("configure an isolated TEST_CUSTOMER_BILL_POSTGRES_DSN")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			if dialect == common.DatabaseTypeSQLite {
				sqlDB.SetMaxOpenConns(1)
				require.ErrorContains(t, CheckCustomerBillingSchema(db), "complete the master node migration")
			}
			previousDB, previousLOG := DB, LOG_DB
			mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
			DB, LOG_DB = db, db
			common.SetDatabaseTypes(dialect, dialect)
			t.Cleanup(func() {
				DB, LOG_DB = previousDB, previousLOG
				common.SetDatabaseTypes(mainType, logType)
				require.NoError(t, sqlDB.Close())
			})
			for range 2 {
				require.NoError(t, db.AutoMigrate(&User{}, &FundEntry{}, &TopUp{}, &Log{}, &Task{}, &Midjourney{}, &CustomerBill{}, &CustomerBillEvent{}, &CustomerBillAllocation{}))
			}
			require.NoError(t, CheckCustomerBillingSchema(db))
			id := common.GetUUID()[:12]
			user := User{Username: "bill-" + id, AffCode: id, Quota: 30, CreditLimit: 1000}
			require.NoError(t, db.Create(&user).Error)
			start := time.Now().Add(-48 * time.Hour).Unix()
			end := start + 24*3600
			startCustomerBillingForTest(t, user.Id, start)
			_, err = SettleWalletQuota(user.Id, 0, 100, CustomerBillUsage{Reference: id, ModelName: "shared-model", OccurredAt: start})
			require.NoError(t, err)
			period := CustomerBillPeriod{Start: start, End: end, Due: end + 30*86400}
			draft, err := PreviewCustomerBill(user.Id, period)
			require.NoError(t, err)
			_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: id + "-early", QuotaDelta: 20, CashFen: 2000}, common.RoleRootUser)
			require.NoError(t, err)
			_, err = IssueCustomerBill(user.Id, common.RoleRootUser, 1, period, draft.Revision)
			require.ErrorIs(t, err, ErrCustomerBillChanged)
			draft, err = PreviewCustomerBill(user.Id, period)
			require.NoError(t, err)

			var wg sync.WaitGroup
			results := make(chan error, 2)
			for range 2 {
				wg.Go(func() {
					_, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period, draft.Revision)
					results <- err
				})
			}
			wg.Wait()
			close(results)
			var issued, overlapping int
			for err := range results {
				if err == nil {
					issued++
				} else {
					require.ErrorIs(t, err, ErrCustomerBillOverlap)
					overlapping++
				}
			}
			require.Equal(t, 1, issued)
			require.Equal(t, 1, overlapping)

			items, count, err := ListCustomerBills(user.Id, 10, 0)
			require.NoError(t, err)
			require.EqualValues(t, 1, count)
			require.Len(t, items, 1)
			require.EqualValues(t, 50, items[0].OutstandingQuota)
			_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: id + "-late", QuotaDelta: 30, CashFen: 3000}, common.RoleRootUser)
			require.NoError(t, err)
			view, err := GetCustomerBill(user.Id, items[0].Id)
			require.NoError(t, err)
			require.EqualValues(t, 20, view.RepaidAtIssueQuota)
			require.EqualValues(t, 50, view.OriginalDueQuota)
			require.EqualValues(t, 50, view.RepaidQuota)
			require.EqualValues(t, 20, view.OutstandingQuota)
			require.Len(t, view.Payments, 2)

			t.Run("payment with missing usage", testCustomerBillPaymentSurvivesMissingUsage)
			t.Run("late charge from an earlier period", testCustomerBillRepaysEarlierPeriodFirst)
			t.Run("payment before earlier adjustment in the same second", testCustomerBillPaymentBeforeLaterAdjustment)
			t.Run("cash receipts honor bill exchange rates and settle in order", testCustomerBillCashSettlement)
			t.Run("pre-issue receipt keeps its actual CNY across two periods", testCustomerBillRepaidBeforeIssue)
			t.Run("sub-cent debt can be paid", testCustomerBillSubCentSettlement)
			t.Run("partial cash smaller than one quota", testCustomerBillPartialCashBelowQuota)
			t.Run("paid cash comes back on a task refund", testCustomerBillReturnsCashOnRefund)
			t.Run("partial refund returns fractional cash only once", testCustomerBillPartialRefundReturnsFractionalCash)
			t.Run("opening debt keeps fractional quota before issued bill", testCustomerBillOpeningDebtPreservesWalletRemainder)
			t.Run("ledger gaps without receipts require review", testCustomerBillGapWithoutReceipt)
			t.Run("Midjourney task identity", testCustomerBillMidjourneyTaskIdentity)
			t.Run("automatic billing on credit grant", testCustomerBillStartsOnCreditGrant)
			t.Run("credit grant rolls back if opening fails", testCustomerBillCreditGrantRollsBack)
			t.Run("existing credit starts billing on first use", testCustomerBillStartsOnExistingCreditUsage)
			t.Run("existing credit starts billing when opening bills", testCustomerBillStartsOnExistingCreditStatus)
		})
	}
}

func testCustomerBillStartsOnCreditGrant(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_limit", 0).Error)
	require.NoError(t, SetUserCreditLimit(user.Id, 0))
	require.NoError(t, DB.First(&user, user.Id).Error)
	require.Zero(t, user.CustomerBillingStartedAt)

	require.NoError(t, SetUserCreditLimit(user.Id, 500))
	require.NoError(t, DB.First(&user, user.Id).Error)
	startedAt := user.CustomerBillingStartedAt
	require.Positive(t, startedAt)
	require.NoError(t, SetUserCreditLimit(user.Id, 600))
	require.NoError(t, SetUserCreditLimit(user.Id, 0))
	require.NoError(t, DB.First(&user, user.Id).Error)
	require.Equal(t, startedAt, user.CustomerBillingStartedAt)
	var count int64
	require.NoError(t, DB.Model(&CustomerBillEvent{}).Where("user_id = ? AND kind = ?", user.Id, customerBillOpening).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func testCustomerBillCreditGrantRollsBack(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	conflict := CustomerBillEvent{UserID: user.Id, EventKey: customerBillOpening, Kind: customerBillOpening}
	require.NoError(t, DB.Create(&conflict).Error)
	require.Error(t, SetUserCreditLimit(user.Id, 2000))
	updated, err := GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Equal(t, user.CreditLimit, updated.CreditLimit)
	require.NoError(t, DB.First(&user, user.Id).Error)
	require.Zero(t, user.CustomerBillingStartedAt)
}

func testCustomerBillStartsOnExistingCreditUsage(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_used", 40).Error)
	credit, err := SettleWalletQuota(user.Id, 0, 15, CustomerBillUsage{
		Reference: "first-after-upgrade", ModelName: "model",
	})
	require.NoError(t, err)
	require.Equal(t, 15, credit)
	var events []CustomerBillEvent
	require.NoError(t, DB.Where("user_id = ?", user.Id).Order("id").Find(&events).Error)
	require.Len(t, events, 2)
	require.Equal(t, customerBillOpening, events[0].Kind)
	require.EqualValues(t, 40, events[0].RemainingQuota)
	require.Equal(t, customerBillCharge, events[1].Kind)
	require.EqualValues(t, 15, events[1].RemainingQuota)
}

func testCustomerBillStartsOnExistingCreditStatus(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_used", 22).Error)
	status, err := GetCustomerBillingStatus(user.Id)
	require.NoError(t, err)
	require.Positive(t, status.StartedAt)
	require.EqualValues(t, 22, status.HistoricalOutstandingQuota)
	require.Zero(t, status.PendingRepaymentQuota)
}

func startCustomerBillingForTest(t *testing.T, userID int, startedAt int64) {
	t.Helper()
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		query, err := creditUserForUpdate(tx, userID)
		if err != nil {
			return err
		}
		var user User
		if err := lockForUpdate(query).Take(&user).Error; err != nil {
			return err
		}
		return startCustomerBillingOnCredit(tx, &user, startedAt)
	}))
}

func createCustomerBillPaymentTestUser(t *testing.T) User {
	t.Helper()
	id := common.GetUUID()[:12]
	user := User{Username: "receipt-" + id, AffCode: id, CreditLimit: 1000}
	require.NoError(t, DB.Create(&user).Error)
	return user
}

func testCustomerBillPaymentSurvivesMissingUsage(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-48 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_used", 20).Error)
	_, err := RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-before-enable", QuotaDelta: 20}, common.RoleRootUser)
	require.NoError(t, err)
	startCustomerBillingForTest(t, user.Id, start)
	require.NoError(t, IncreaseUserQuota(user.Id, 15, true))
	walletUsage := CustomerBillUsage{Reference: "wallet-only", OccurredAt: start}
	credit, err := SettleWalletQuota(user.Id, 0, 15, walletUsage)
	require.NoError(t, err)
	require.Zero(t, credit)
	// Simulate a wallet charge committed before its statement detail was available.
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_used", 40).Error)
	receipt := FundEntry{UserId: user.Id, RefId: user.AffCode + "-after-enable", QuotaDelta: 40, CashFen: 4000}
	repaid, err := RecordAdminCashPrepay(receipt, common.RoleRootUser)
	require.NoError(t, err)
	require.EqualValues(t, 40, repaid)
	_, err = RecordAdminCashPrepay(receipt, common.RoleRootUser)
	require.ErrorIs(t, err, ErrPaymentReferenceRecorded)
	var updated User
	require.NoError(t, DB.First(&updated, user.Id).Error)
	require.Zero(t, updated.CreditUsed)
	require.Equal(t, 60, updated.CreditSettled)
	status, err := GetCustomerBillingStatus(user.Id)
	require.NoError(t, err)
	require.EqualValues(t, 40, status.PendingRepaymentQuota)
	_, err = IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.ErrorIs(t, err, ErrCustomerBillBalance)
	_, err = RefundWalletCreditWithUsage(user.Id, 15, 0, walletUsage.adjustment("refund", 15))
	require.NoError(t, err)
	updated, err = GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Equal(t, 15, updated.Quota)
	require.Zero(t, updated.CreditUsed)

	require.NoError(t, recordCustomerBillCharge(DB, user.Id, 40, 40, CustomerBillUsage{
		Reference: "recovered", ModelName: "model", OccurredAt: start,
	}))
	issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	require.Zero(t, issued.OutstandingQuota)
	require.EqualValues(t, 40, issued.RepaidQuota)
	require.Len(t, issued.Payments, 1)
	view, err := GetCustomerBill(user.Id, issued.Id)
	require.NoError(t, err)
	require.Equal(t, issued.Payments, view.Payments)
	status, err = GetCustomerBillingStatus(user.Id)
	require.NoError(t, err)
	require.Zero(t, status.PendingRepaymentQuota)
}

func testCustomerBillRepaysEarlierPeriodFirst(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	previous := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	current := CustomerBillPeriod{Start: previous.End, End: previous.End + 86400, Due: previous.Due}
	startCustomerBillingForTest(t, user.Id, start)
	_, err := SettleWalletQuota(user.Id, 0, 30, CustomerBillUsage{Reference: "older", OccurredAt: previous.Start})
	require.NoError(t, err)
	older, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, previous)
	require.NoError(t, err)
	_, err = SettleWalletQuota(user.Id, 0, 90, CustomerBillUsage{Reference: "newer", OccurredAt: current.Start})
	require.NoError(t, err)
	_, err = ChargeLegacyWalletWithUsage(user.Id, 20, CustomerBillUsage{Reference: "late", ParentReference: "older", Adjustment: true})
	require.NoError(t, err)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode, QuotaDelta: 40}, common.RoleRootUser)
	require.NoError(t, err)

	view, err := GetCustomerBill(user.Id, older.Id)
	require.NoError(t, err)
	require.EqualValues(t, 40, view.RepaidQuota)
	require.EqualValues(t, 10, view.OutstandingQuota)
	draft, err := PreviewCustomerBill(user.Id, current)
	require.NoError(t, err)
	require.Zero(t, draft.RepaidQuota)
	require.EqualValues(t, 90, draft.OutstandingQuota)
}

func testCustomerBillPaymentBeforeLaterAdjustment(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	prior := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	current := CustomerBillPeriod{Start: prior.End, End: prior.End + 86400, Due: prior.Due}
	startCustomerBillingForTest(t, user.Id, start)
	oldRef := user.AffCode + "-old-task"
	_, err := SettleWalletQuota(user.Id, 0, 10, CustomerBillUsage{Reference: oldRef, OccurredAt: start})
	require.NoError(t, err)
	oldBill, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, prior)
	require.NoError(t, err)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-old-pay", QuotaDelta: 10}, common.RoleRootUser)
	require.NoError(t, err)
	_, err = SettleWalletQuota(user.Id, 0, 100, CustomerBillUsage{Reference: user.AffCode + "-new", OccurredAt: current.Start})
	require.NoError(t, err)
	currentBill, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, current)
	require.NoError(t, err)
	second := common.GetTimestamp()
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-new-pay", QuotaDelta: 100, CreatedAt: second}, common.RoleRootUser)
	require.NoError(t, err)
	_, err = ChargeLegacyWalletWithUsage(user.Id, 50, CustomerBillUsage{
		Reference: user.AffCode + "-adjustment", ParentReference: oldRef, OccurredAt: second, Adjustment: true,
	})
	require.NoError(t, err)
	oldView, err := GetCustomerBill(user.Id, oldBill.Id)
	require.NoError(t, err)
	newView, err := GetCustomerBill(user.Id, currentBill.Id)
	require.NoError(t, err)
	require.EqualValues(t, 50, oldView.OutstandingQuota)
	require.Zero(t, newView.OutstandingQuota)
}

func testCustomerBillCashSettlement(t *testing.T) {
	testCustomerBillCurrency(t, 7, 10)
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	first := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	second := CustomerBillPeriod{Start: first.End, End: first.End + 86400, Due: first.Due}
	startCustomerBillingForTest(t, user.Id, start)
	_, err := SettleWalletQuota(user.Id, 0, 100, CustomerBillUsage{Reference: user.AffCode + "-first", OccurredAt: start})
	require.NoError(t, err)
	older, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, first)
	require.NoError(t, err)
	require.Equal(t, "70.00", older.OutstandingCNY)
	operation_setting.USDExchangeRate = 8
	_, err = SettleWalletQuota(user.Id, 0, 100, CustomerBillUsage{Reference: user.AffCode + "-second", OccurredAt: second.Start})
	require.NoError(t, err)
	newer, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, second)
	require.NoError(t, err)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-transfer", QuotaDelta: 125, CashFen: 10000}, common.RoleRootUser)
	require.NoError(t, err)
	previous, err := GetCustomerBill(user.Id, older.Id)
	require.NoError(t, err)
	current, err := GetCustomerBill(user.Id, newer.Id)
	require.NoError(t, err)
	require.Zero(t, previous.OutstandingQuota)
	require.Equal(t, "0.00", previous.OutstandingCNY)
	require.Equal(t, "70.00", previous.RepaidCNY)
	require.EqualValues(t, 63, current.OutstandingQuota)
	require.Equal(t, "50.00", current.OutstandingCNY)
	require.Equal(t, "30.00", current.RepaidCNY)
	require.Len(t, current.Payments, 1)
	require.Equal(t, "30.00", current.Payments[0].AppliedCNY)
	items, _, err := ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	require.Equal(t, current.OutstandingCNY, items[0].OutstandingCNY)

	order := TopUp{UserId: user.Id, TradeNo: user.AffCode + "-final", Amount: 8, Money: 60,
		PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending}
	require.NoError(t, order.Insert())
	repeated, err := RechargeEpay(order.TradeNo, "alipay", "")
	require.NoError(t, err)
	require.False(t, repeated)
	repeated, err = RechargeEpay(order.TradeNo, "alipay", "")
	require.NoError(t, err)
	require.True(t, repeated)
	current, err = GetCustomerBill(user.Id, newer.Id)
	require.NoError(t, err)
	require.Zero(t, current.OutstandingQuota)
	require.Equal(t, "0.00", current.OutstandingCNY)
	require.Equal(t, "80.00", current.RepaidCNY)
	require.Len(t, current.Payments, 2)
	require.Equal(t, "50.00", current.Payments[1].AppliedCNY)
	account, err := GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Zero(t, account.CreditUsed)
	require.Equal(t, 13, account.Quota)
}

func testCustomerBillSubCentSettlement(t *testing.T) {
	testCustomerBillCurrency(t, 1, 1000)
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	startCustomerBillingForTest(t, user.Id, start)
	_, err := SettleWalletQuota(user.Id, 0, 4, CustomerBillUsage{Reference: user.AffCode + "-small", OccurredAt: start})
	require.NoError(t, err)
	bill, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	require.Equal(t, "0.01", bill.OutstandingCNY)
	require.Equal(t, "0.01", bill.DueAtIssueCNY)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-cent", QuotaDelta: 10, CashFen: 1}, common.RoleRootUser)
	require.NoError(t, err)
	view, err := GetCustomerBill(user.Id, bill.Id)
	require.NoError(t, err)
	require.Zero(t, view.OutstandingQuota)
	require.Equal(t, "0.00", view.OutstandingCNY)
	require.Equal(t, "0.01", view.Payments[0].AppliedCNY)
	require.NoError(t, SetUserCreditLimit(user.Id, 0))
	account, err := GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Zero(t, account.Quota)
}

func testCustomerBillRepaidBeforeIssue(t *testing.T) {
	testCustomerBillCurrency(t, 7, 10)
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	first := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	second := CustomerBillPeriod{Start: first.End, End: first.End + 86400, Due: first.Due}
	startCustomerBillingForTest(t, user.Id, start)
	for _, period := range []CustomerBillPeriod{first, second} {
		_, err := SettleWalletQuota(user.Id, 0, 50, CustomerBillUsage{Reference: common.GetUUID(), OccurredAt: period.Start})
		require.NoError(t, err)
	}
	_, err := RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-paid", QuotaDelta: 100, CashFen: 7000}, common.RoleRootUser)
	require.NoError(t, err)
	operation_setting.USDExchangeRate = 8
	for _, period := range []CustomerBillPeriod{first, second} {
		preview, err := PreviewCustomerBill(user.Id, period)
		require.NoError(t, err)
		require.Equal(t, "35.00", preview.RepaidCNY)
		require.Equal(t, "35.00", preview.RepaidAtIssueCNY)
		issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
		require.NoError(t, err)
		require.Equal(t, "35.00", issued.RepaidAtIssueCNY)
		require.Equal(t, "35.00", issued.RepaidCNY)
		require.Equal(t, "0.00", issued.OutstandingCNY)
		require.Equal(t, "0.00", issued.RepaidAfterIssueCNY)
		require.Len(t, issued.Payments, 1)
		require.Equal(t, "35.00", issued.Payments[0].AppliedCNY)
	}
}

func testCustomerBillPartialCashBelowQuota(t *testing.T) {
	testCustomerBillCurrency(t, 7, 1)
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	startCustomerBillingForTest(t, user.Id, start)
	_, err := SettleWalletQuota(user.Id, 0, 1, CustomerBillUsage{Reference: user.AffCode, OccurredAt: start})
	require.NoError(t, err)
	issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-partial", QuotaDelta: 1, CashFen: 200}, common.RoleRootUser)
	require.NoError(t, err)
	view, err := GetCustomerBill(user.Id, issued.Id)
	require.NoError(t, err)
	require.Equal(t, "5.00", view.OutstandingCNY)
	require.Equal(t, "2.00", view.RepaidCNY)
	require.EqualValues(t, 1, view.OutstandingQuota)
	_, err = RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode + "-remainder", QuotaDelta: 1, CashFen: 500}, common.RoleRootUser)
	require.NoError(t, err)
	view, err = GetCustomerBill(user.Id, issued.Id)
	require.NoError(t, err)
	require.Equal(t, "0.00", view.OutstandingCNY)
	require.Equal(t, "7.00", view.RepaidCNY)
	require.Zero(t, view.OutstandingQuota)
}

func testCustomerBillReturnsCashOnRefund(t *testing.T) {
	testCustomerBillCurrency(t, 1, 1)
	start := time.Now().Add(-72 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	for _, paidInFull := range []bool{false, true} {
		operation_setting.USDExchangeRate = 1
		user := createCustomerBillPaymentTestUser(t)
		startCustomerBillingForTest(t, user.Id, start)
		task := Task{UserId: user.Id, TaskID: user.AffCode + "-cash-refund", Quota: 1, Status: TaskStatusSubmitted}
		credit, err := SettleWalletQuota(user.Id, 0, 1, CustomerBillUsage{
			Reference: task.CustomerBillUsage().Reference, OccurredAt: start,
		})
		require.NoError(t, err)
		task.PrivateData.CreditConsumed = credit
		require.NoError(t, task.Insert())
		other := Task{UserId: user.Id, TaskID: user.AffCode + "-unrelated", Quota: 1, Status: TaskStatusSubmitted}
		other.PrivateData.CreditConsumed, err = SettleWalletQuota(user.Id, 0, 1, CustomerBillUsage{
			Reference: other.CustomerBillUsage().Reference, OccurredAt: start + 1,
		})
		require.NoError(t, err)
		require.NoError(t, other.Insert())
		issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
		require.NoError(t, err)
		operation_setting.USDExchangeRate = 0.001
		_, err = RecordAdminCashPayment(FundEntry{
			UserId: user.Id, RefId: user.AffCode + "-part", QuotaDelta: 500, CashFen: 50,
		}, common.RoleRootUser)
		require.NoError(t, err)
		if paidInFull {
			_, err = RecordAdminCashPayment(FundEntry{
				UserId: user.Id, RefId: user.AffCode + "-final", QuotaDelta: 1500, CashFen: 150,
			}, common.RoleRootUser)
			require.NoError(t, err)
		}
		won, _, err := task.RefundWalletQuota(1)
		require.NoError(t, err)
		require.True(t, won)
		account, err := GetUserCreditBalance(user.Id)
		require.NoError(t, err)
		view, err := GetCustomerBill(user.Id, issued.Id)
		require.NoError(t, err)
		if paidInFull {
			require.Equal(t, "0.00", view.OutstandingCNY)
			require.Equal(t, 1000, account.Quota)
			won, _, err = other.RefundWalletQuota(1)
			require.NoError(t, err)
			require.True(t, won)
			account, err = GetUserCreditBalance(user.Id)
			require.NoError(t, err)
			require.Equal(t, 2000, account.Quota)
		} else {
			require.Equal(t, "1.00", view.OutstandingCNY)
			require.Equal(t, 500, account.Quota)
		}
	}
}

func testCustomerBillPartialRefundReturnsFractionalCash(t *testing.T) {
	testCustomerBillCurrency(t, 1, 1)
	start := time.Now().Add(-72 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	user := createCustomerBillPaymentTestUser(t)
	startCustomerBillingForTest(t, user.Id, start)
	task := Task{UserId: user.Id, TaskID: user.AffCode + "-partial-refund", Quota: 2, Status: TaskStatusSubmitted}
	credit, err := SettleWalletQuota(user.Id, 0, 2, CustomerBillUsage{
		Reference: task.CustomerBillUsage().Reference, OccurredAt: start,
	})
	require.NoError(t, err)
	task.PrivateData.CreditConsumed = credit
	require.NoError(t, task.Insert())
	_, err = IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	_, err = RecordAdminCashPayment(FundEntry{UserId: user.Id, RefId: user.AffCode + "-paid", QuotaDelta: 1500, CashFen: 150}, common.RoleRootUser)
	require.NoError(t, err)
	for _, expected := range []int{500, 1500} {
		won, _, err := task.RefundWalletQuota(1)
		require.NoError(t, err)
		require.True(t, won)
		account, err := GetUserCreditBalance(user.Id)
		require.NoError(t, err)
		require.Equal(t, expected, account.Quota)
	}
}

func testCustomerBillOpeningDebtPreservesWalletRemainder(t *testing.T) {
	testCustomerBillCurrency(t, 1, 100000)
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, DB.Model(&user).Updates(map[string]any{"credit_used": 1, "credit_limit": 5000}).Error)
	start := time.Now().Add(-72 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	startCustomerBillingForTest(t, user.Id, start)
	_, err := SettleWalletQuota(user.Id, 0, 1000, CustomerBillUsage{Reference: user.AffCode, OccurredAt: start})
	require.NoError(t, err)
	issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	require.Equal(t, "0.01", issued.OutstandingCNY)
	receipt, err := RecordAdminCashPayment(FundEntry{UserId: user.Id, RefId: user.AffCode + "-fraction", QuotaDelta: 3000, CashFen: 3}, common.RoleRootUser)
	require.NoError(t, err)
	require.EqualValues(t, 1001, receipt.CreditRepaid)
	require.EqualValues(t, 1999, receipt.WalletAdded)
}

func testCustomerBillGapWithoutReceipt(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	start := time.Now().Add(-72 * time.Hour).Unix()
	period := CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 7*86400}
	startCustomerBillingForTest(t, user.Id, start)
	_, err := SettleWalletQuota(user.Id, 0, 10, CustomerBillUsage{Reference: user.AffCode, OccurredAt: start})
	require.NoError(t, err)
	issued, err := IssueCustomerBill(user.Id, common.RoleRootUser, 1, period)
	require.NoError(t, err)
	require.False(t, issued.PaymentsPending)
	// Simulate the previous binary changing credit without a bill event.
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_used", 8).Error)
	view, err := GetCustomerBill(user.Id, issued.Id)
	require.NoError(t, err)
	require.True(t, view.PaymentsPending)
	status, err := GetCustomerBillingStatus(user.Id)
	require.NoError(t, err)
	require.True(t, status.PaymentsPending)
	require.Zero(t, status.PendingRepaymentQuota)
}

func testCustomerBillCurrency(t *testing.T, rate, units float64) {
	t.Helper()
	previousRate, previousUnits := operation_setting.USDExchangeRate, common.QuotaPerUnit
	operation_setting.USDExchangeRate, common.QuotaPerUnit = rate, units
	t.Cleanup(func() {
		operation_setting.USDExchangeRate, common.QuotaPerUnit = previousRate, previousUnits
	})
}

func testCustomerBillMidjourneyTaskIdentity(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, SetUserCreditLimit(user.Id, user.CreditLimit))
	first := Midjourney{UserId: user.Id, ChannelId: 1, MjId: "provider-task", Code: 1, Quota: 30}
	second := Midjourney{UserId: user.Id, ChannelId: 1, MjId: "provider-task", Code: 21, Quota: 20}
	require.NoError(t, first.InsertWithWalletCharge(0, ""))
	require.NoError(t, second.InsertWithWalletCharge(0, ""))
	_, err := RecordAdminCashPrepay(FundEntry{UserId: user.Id, RefId: user.AffCode, QuotaDelta: 30}, common.RoleRootUser)
	require.NoError(t, err)

	// Reload the selected task as a poller would before refunding it.
	reloaded := GetMjByuId(second.Id)
	require.NotNil(t, reloaded)
	won, reversed, err := reloaded.RefundWalletQuota()
	require.NoError(t, err)
	require.True(t, won)
	require.Equal(t, 20, reversed)
	balance, err := GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Zero(t, balance.CreditUsed)
	require.Zero(t, balance.Quota)
	won, reversed, err = first.RefundWalletQuota()
	require.NoError(t, err)
	require.True(t, won)
	require.Zero(t, reversed)
	balance, err = GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Equal(t, 30, balance.Quota)

	legacyUser := createCustomerBillPaymentTestUser(t)
	require.NoError(t, SetUserCreditLimit(legacyUser.Id, legacyUser.CreditLimit))
	legacy := Midjourney{UserId: legacyUser.Id, ChannelId: 1, MjId: "old-provider-task", Quota: 25}
	legacy.CreditConsumed, err = ChargeLegacyWalletWithUsage(legacyUser.Id, legacy.Quota, CustomerBillUsage{Reference: "midjourney:old-provider-task"})
	require.NoError(t, err)
	require.NoError(t, legacy.Insert())
	won, reversed, err = legacy.RefundWalletQuota()
	require.NoError(t, err)
	require.True(t, won)
	require.Equal(t, 25, reversed)
}
