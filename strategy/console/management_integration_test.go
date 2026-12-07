//go:build integration

package console

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"gorm.io/gorm"

	"github.com/hmlax/muskdeer/deer/migrate/schemaformat"
	config "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/strategy/console/v1"
	strategy "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/postgres"
	"github.com/hmlax/muskdeer/deer/rpcsecurity"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/strategyregistry"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

func testDatabase(ctx context.Context, t *testing.T) *gorm.DB {
	t.Helper()
	database := os.Getenv("MUSKDEER_TEST_POSTGRES_DATABASE")
	port, err := strconv.ParseUint(os.Getenv("MUSKDEER_TEST_POSTGRES_PORT"), 10, 16)
	if err != nil || !strings.HasPrefix(database, "muskdeer_test_") {
		t.Fatal("isolated PostgreSQL test database required")
	}
	connection, err := postgres.New(ctx, &config.Postgres{
		Host:             "127.0.0.1",
		Port:             uint32(port),
		Database:         database,
		Username:         os.Getenv("MUSKDEER_TEST_POSTGRES_USERNAME"),
		PasswordEnv:      "MUSKDEER_TEST_POSTGRES_PASSWORD",
		SslMode:          postgres.SSLModeDisable,
		Schema:           "public",
		MaxOpenConns:     4,
		MaxIdleConns:     2,
		ConnectTimeout:   durationpb.New(time.Second),
		StatementTimeout: durationpb.New(5 * time.Second),
		MaxLifetime:      durationpb.New(time.Minute),
		MaxIdleTime:      durationpb.New(time.Minute),
	}, "current-state-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := connection.Close(); err != nil {
			t.Error(err)
		}
	})
	db := connection.GORM()
	if !db.WithContext(ctx).Migrator().HasTable(&model.SchemaMigration{}) {
		if err := schemaformat.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if err := schemaformat.Check(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}
func TestManagementScopeCASAndStoppedStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	db := testDatabase(ctx, t)
	product := &model.Instrument{
		Symbol:          "BTCUSDT",
		BaseAsset:       "BTC",
		QuoteAsset:      "USDT",
		PriceTick:       "0.1",
		QuantityStep:    "0.001",
		MinNotional:     "1",
		Status:          domain.InstrumentStatusTrading,
		ExecutionVenue:  native.Venue,
		MetadataVersion: 1,
	}
	if err := db.WithContext(ctx).Model(&model.Instrument{}).Create(product).Error; err != nil {
		t.Fatal(err)
	}
	secondProduct := proto.CloneOf(product)
	secondProduct.Id = 0
	secondProduct.Symbol = "ETHUSDT"
	secondProduct.BaseAsset = "ETH"
	if err := db.WithContext(ctx).Model(&model.Instrument{}).Create(secondProduct).Error; err != nil {
		t.Fatal(err)
	}
	products := []*model.Instrument{product, secondProduct}
	accounts := []string{native.ScopeKey(10001, 10001), native.ScopeKey(10002, 10002)}
	for index, account := range accounts {
		if err := db.WithContext(ctx).Model(&model.ExecutionShardLease{}).Create(&model.ExecutionShardLease{AccountId: account}).Error; err != nil {
			t.Fatal(err)
		}
		budget := &model.TradingAccountPolicy{
			AccountId:            account,
			UserId:               int64(10001 + index),
			FundId:               int64(10001 + index),
			Symbol:               products[index].Symbol,
			MarketDataSource:     native.Source,
			PriceTick:            product.PriceTick,
			QuantityStep:         product.QuantityStep,
			Leverage:             10,
			MaximumNotional:      "1000",
			MaximumOrderNotional: "100",
			ObservedNotional:     "0",
			ReservedNotional:     "0",
			AvailableQuote:       "1000",
			WorstFeeRate:         "0.001",
			Enabled:              true,
			CutoverCompleted:     true,
		}
		if err := db.WithContext(ctx).Model(&model.TradingAccountPolicy{}).Create(budget).Error; err != nil {
			t.Fatal(err)
		}
	}
	parameters := &common.StrategyInstanceParameters{
		SchemaVersion: 1,
		Execution: &common.StrategyExecutionParameters{
			PollIntervalMs:     200,
			OperationTimeoutMs: 2000,
			LeaseTtlMs:         10000,
			Leverage:           10,
		},
		MarketMaker: &common.DepthMakerParameters{
			Depth:               20,
			QuantityFraction:    "0.1",
			ReplacementFraction: "0.1",
			BridgeSlots:         1,
		},
	}
	var rows []*strategy.StrategyInstance
	for index, account := range accounts {
		row, err := instanceconfig.Manage(ctx, db, instanceconfig.ManagementWrite{
			Operation: instanceconfig.ManagementCreate,
			Subject:   "user:1",
			RequestID: strings.Repeat("a", 20),
			Input: &common.StrategyInstanceInput{
				InstanceKey:      fmtKey(index),
				TemplateId:       strategyregistry.MakerTemplateID,
				TemplateRevision: 1,
				AccountId:        account,
				InstrumentId:     products[index].Id,
				MarketDataSource: native.Source,
				Parameters:       proto.CloneOf(parameters),
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	// The package shares one database, so count only this test's instances.
	active, err := instanceconfig.Load(ctx, db)
	if err != nil || ownInstances(active, rows) != 0 {
		t.Fatalf("active=%d err=%v", ownInstances(active, rows), err)
	}
	all, err := instanceconfig.LoadAll(ctx, db)
	if err != nil || ownInstances(all, rows) != 2 {
		t.Fatalf("all=%d err=%v", ownInstances(all, rows), err)
	}
	server := &Server{db: db}
	actor := &pb.Actor{
		Subject:           "user:2",
		TenantId:          7,
		AllowedAccountIds: []string{accounts[0]},
	}
	operator := operatorContext(ctx, rpcsecurity.ServiceOperator)
	page, err := server.ListAccounts(operator, &pb.ListRequest{Actor: actor})
	if err != nil || page.GetTotal() != 1 || page.Items[0].AccountId != accounts[0] {
		t.Fatalf("scoped accounts=%v err=%v", page, err)
	}
	empty, err := server.ListAccounts(operator, &pb.ListRequest{
		Actor:     actor,
		AccountId: accounts[1],
	})
	if err != nil || empty.GetTotal() != 0 {
		t.Fatalf("foreign exact account escaped scope: %v %v", empty, err)
	}
	if _, err := server.row(operator, actor, rows[1].Id); status.Code(err) != codes.NotFound {
		t.Fatalf("foreign instance=%v", err)
	}
	verifyManagementTransitions(ctx, t, db, rows, accounts, parameters)
}
func ownInstances(loaded []*instanceconfig.Instance, rows []*strategy.StrategyInstance) int {
	count := 0
	for _, instance := range loaded {
		for _, row := range rows {
			if instance.ID == row.Id {
				count++
			}
		}
	}
	return count
}

func verifyManagementTransitions(ctx context.Context, t *testing.T, db *gorm.DB, rows []*strategy.StrategyInstance, accounts []string, parameters *common.StrategyInstanceParameters) {
	t.Helper()
	command := instanceconfig.ManagementWrite{
		Operation:              instanceconfig.ManagementStart,
		Subject:                "user:2",
		RequestID:              strings.Repeat("b", 20),
		ID:                     rows[0].Id,
		ExpectedRevision:       1,
		ExpectedControlVersion: 1,
		Accounts:               []string{accounts[0]},
	}
	var group sync.WaitGroup
	outcomes := make(chan error, 2)
	for range 2 {
		group.Go(func() { _, err := instanceconfig.Manage(ctx, db, command, nil); outcomes <- err })
	}
	group.Wait()
	close(outcomes)
	success, conflicts := 0, 0
	for err := range outcomes {
		switch {
		case err == nil:
			success++
		case errors.Is(err, instanceconfig.ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("success=%d conflicts=%d", success, conflicts)
	}
	if ok, err := instanceconfig.Active(ctx, db, rows[0].Id, 1); err != nil || !ok {
		t.Fatalf("started current revision not admitted: %v", err)
	}
	command.Operation = instanceconfig.ManagementStop
	command.ExpectedControlVersion = 2
	stopped, err := instanceconfig.Manage(ctx, db, command, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Revision != 1 || stopped.DesiredRunning || stopped.RequestedConfigVersion != 3 {
		t.Fatalf("stop lost config identity: %v", stopped)
	}
	if ok, err := instanceconfig.Active(ctx, db, rows[0].Id, 1); err != nil || ok {
		t.Fatalf("stopped instance admitted: %v", err)
	}
	updated := proto.CloneOf(parameters)
	updated.MarketMaker.Depth = 10
	command.Operation = instanceconfig.ManagementUpdate
	command.ExpectedControlVersion = 3
	command.Input = &common.StrategyInstanceInput{Parameters: updated}
	changed, err := instanceconfig.Manage(ctx, db, command, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A maker-only edit is read live, so it keeps the revision (no restart).
	if changed.Revision != 1 || changed.RequestedConfigVersion != 4 || changed.Parameters.ManagementChange != nil {
		t.Fatalf("maker-only edit: revision=%d control=%d", changed.Revision, changed.RequestedConfigVersion)
	}
	var history []*strategy.StrategyConfigVersion
	if err := db.WithContext(ctx).Model(&strategy.StrategyConfigVersion{}).Where("instance_id = ?", rows[0].Id).Order("version").Find(&history).Error; err != nil {
		t.Fatal(err)
	}
	if len(history) != 4 || history[3].Parameters.GetManagementChange().GetOperation() != instanceconfig.ManagementUpdate || history[1].CreatedBy != "user:2" {
		t.Fatalf("incomplete management audit: %v", history)
	}
	verifyLiveMakerEdits(ctx, t, db, command, updated)
	command.ID = rows[1].Id
	command.ExpectedRevision = 1
	command.ExpectedControlVersion = 1
	command.Operation = instanceconfig.ManagementUpdate
	command.Input = &common.StrategyInstanceInput{Parameters: updated}
	if _, err := instanceconfig.Manage(ctx, db, command, nil); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("foreign account mutation=%v", err)
	}
}

// verifyLiveMakerEdits starts from the stopped instance at revision 1,
// control version 4, after a maker-only edit.
func verifyLiveMakerEdits(ctx context.Context, t *testing.T, db *gorm.DB, command instanceconfig.ManagementWrite, current *common.StrategyInstanceParameters) {
	t.Helper()
	// Execution timing is read live as well: a stopped edit keeps the revision.
	slower := proto.CloneOf(current)
	slower.Execution.PollIntervalMs = 300
	command.Operation, command.ExpectedRevision, command.ExpectedControlVersion = instanceconfig.ManagementUpdate, 1, 4
	command.Input = &common.StrategyInstanceInput{Parameters: slower}
	changed, err := instanceconfig.Manage(ctx, db, command, nil)
	if err != nil || changed.Revision != 1 || changed.RequestedConfigVersion != 5 {
		t.Fatalf("timing edit=%v err=%v", changed, err)
	}
	// The leverage snapshot still needs a new, restart-loaded revision.
	levered := proto.CloneOf(slower)
	levered.Execution.Leverage = 5
	command.ExpectedControlVersion = 5
	command.Input = &common.StrategyInstanceInput{Parameters: levered}
	changed, err = instanceconfig.Manage(ctx, db, command, nil)
	if err != nil || changed.Revision != 2 || changed.RequestedConfigVersion != 6 {
		t.Fatalf("leverage edit=%v err=%v", changed, err)
	}
	command.Operation, command.ExpectedRevision, command.ExpectedControlVersion, command.Input = instanceconfig.ManagementStart, 2, 6, nil
	if _, err := instanceconfig.Manage(ctx, db, command, nil); err != nil {
		t.Fatal(err)
	}
	if maker, err := instanceconfig.CurrentMaker(ctx, db, command.ID, 2); err != nil || maker.GetDepth() != 10 {
		t.Fatalf("running maker parameters=%v err=%v", maker, err)
	}
	verifyRunningEdits(ctx, t, db, command, levered)
}

// verifyRunningEdits starts from the running instance at revision 2, control
// version 7, whose parameters are levered.
func verifyRunningEdits(ctx context.Context, t *testing.T, db *gorm.DB, command instanceconfig.ManagementWrite, levered *common.StrategyInstanceParameters) {
	t.Helper()
	live := proto.CloneOf(levered)
	live.MarketMaker.Depth, live.MarketMaker.QuantityFraction = 5, "0.2"
	command.Operation, command.ExpectedControlVersion = instanceconfig.ManagementUpdate, 7
	command.Input = &common.StrategyInstanceInput{Parameters: live}
	if _, err := instanceconfig.Manage(ctx, db, command, nil); !errors.Is(err, instanceconfig.ErrInvalid) {
		t.Fatalf("running edit without a ladder check=%v", err)
	}
	var budget model.TradingAccountPolicy
	if err := db.WithContext(ctx).Model(&model.TradingAccountPolicy{}).Where("account_id = ?", command.Accounts[0]).Take(&budget).Error; err != nil {
		t.Fatal(err)
	}
	profile, err := venueconfig.ProfileFromBudget(&budget)
	if err != nil {
		t.Fatal(err)
	}
	profile.StrategyInstanceId = command.ID
	check := &instanceconfig.StartCheck{PolicyUpdatedAt: budget.UpdateAt, Profile: profile, RequiredNotional: "1001", ValidUntilMs: time.Now().Add(time.Minute).UnixMilli()}
	command.StartCheck = check
	if _, err := instanceconfig.Manage(ctx, db, command, nil); !errors.Is(err, instanceconfig.ErrMakerBudget) {
		t.Fatalf("running edit over the account total=%v", err)
	}
	// A running timing edit keeps the ladder, so it needs no ladder check.
	timing := proto.CloneOf(levered)
	timing.Execution.OperationTimeoutMs, timing.Execution.LeaseTtlMs = 1500, 12000
	command.StartCheck, command.Input = nil, &common.StrategyInstanceInput{Parameters: timing}
	changed, err := instanceconfig.Manage(ctx, db, command, nil)
	if err != nil || changed.Revision != 2 || changed.RequestedConfigVersion != 8 || !changed.DesiredRunning {
		t.Fatalf("running timing edit=%v err=%v", changed, err)
	}
	relevered := proto.CloneOf(timing)
	relevered.Execution.Leverage = 10
	command.ExpectedControlVersion, command.Input = 8, &common.StrategyInstanceInput{Parameters: relevered}
	if _, err := instanceconfig.Manage(ctx, db, command, nil); !errors.Is(err, instanceconfig.ErrConflict) {
		t.Fatalf("running leverage edit=%v", err)
	}
	live = proto.CloneOf(timing)
	live.MarketMaker.Depth, live.MarketMaker.QuantityFraction = 5, "0.2"
	command.Input = &common.StrategyInstanceInput{Parameters: live}
	check.RequiredNotional = "900"
	command.StartCheck = check
	changed, err = instanceconfig.Manage(ctx, db, command, nil)
	if err != nil || changed.Revision != 2 || changed.RequestedConfigVersion != 9 || !changed.DesiredRunning {
		t.Fatalf("live maker edit=%v err=%v", changed, err)
	}
	if maker, err := instanceconfig.CurrentMaker(ctx, db, command.ID, 2); err != nil || maker.GetDepth() != 5 || maker.GetQuantityFraction() != "0.2" {
		t.Fatalf("live maker parameters=%v err=%v", maker, err)
	}
	if maker, err := instanceconfig.CurrentMaker(ctx, db, command.ID, 1); err != nil || maker != nil {
		t.Fatalf("an older revision read live parameters: %v %v", maker, err)
	}
	// The database still refuses a fixed-value edit that keeps the revision.
	hidden := proto.CloneOf(live)
	hidden.Execution.Leverage = 10
	err = db.WithContext(ctx).Model(&strategy.StrategyInstance{}).Where("id = ?", command.ID).Select("Parameters").Updates(&strategy.StrategyInstance{Parameters: hidden}).Error
	if err == nil || !strings.Contains(err.Error(), "next instance revision") {
		t.Fatalf("leverage edit kept the revision: %v", err)
	}
	var history []*strategy.StrategyConfigVersion
	if err := db.WithContext(ctx).Model(&strategy.StrategyConfigVersion{}).Where("instance_id = ?", command.ID).Order("version").Find(&history).Error; err != nil {
		t.Fatal(err)
	}
	last := history[len(history)-1]
	if len(history) != 9 || last.Version != 9 || last.Parameters.GetMarketMaker().GetDepth() != 5 || last.Parameters.GetExecution().GetOperationTimeoutMs() != 1500 || last.Parameters.GetManagementChange().GetOperation() != instanceconfig.ManagementUpdate {
		t.Fatalf("live edit audit=%v", last)
	}
	command.StartCheck = nil
}
func fmtKey(index int) string { return "console-maker-" + strconv.Itoa(index) }
