package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cpa-usage-keeper/internal/config"
	"cpa-usage-keeper/internal/entities"
	"cpa-usage-keeper/internal/repository"
	"cpa-usage-keeper/internal/repository/dto"

	"gorm.io/gorm"
)

type billingFixture struct {
	db      *gorm.DB
	readDB  *gorm.DB
	service BillingProvider
	cfg     config.Config
	request dto.SaveBillingBillRequest
	start   time.Time
	end     time.Time
	keys    []entities.CPAAPIKey
}

func newBillingFixture(t *testing.T) *billingFixture {
	t.Helper()
	f := &billingFixture{cfg: config.Config{SQLitePath: filepath.Join(t.TempDir(), "billing.db")}}
	var err error
	f.db, f.readDB, err = repository.OpenDatabasePools(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.close(t) })
	f.service = NewBillingService(f.db)
	f.start = time.Date(2026, 5, 1, 0, 0, 0, 500000000, time.UTC)
	f.end = f.start.Add(2 * time.Second)
	f.request = dto.SaveBillingBillRequest{AuthIndex: "account-a", Cycle: 1,
		WindowStart: "2026-04-30T20:00:00.500000000-04:00", WindowEnd: "2026-05-01T08:00:02.500000000+08:00", Fee: "1.00"}
	plan := "Pro20x"
	identities := []entities.UsageIdentity{
		{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "account-a", Name: "Account A", PlanType: &plan, ActiveStart: &f.start, ActiveUntil: &f.end},
		{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "account-b", Name: "Account B", IsDeleted: true},
		{AuthType: entities.UsageIdentityAuthTypeAIProvider, Identity: "provider-a", Name: "Not a subscription account"},
	}
	if err := f.db.Create(&identities).Error; err != nil {
		t.Fatal(err)
	}
	f.keys = []entities.CPAAPIKey{
		{APIKey: "sk-billing-member-one-secret", KeyAlias: "Shared label"},
		{APIKey: "sk-billing-member-two-secret", KeyAlias: "Shared label", IsDeleted: true},
	}
	if err := f.db.Create(&f.keys).Error; err != nil {
		t.Fatal(err)
	}
	alias := "priced-model"
	priorityCost, standardCost, available := 2.0, 1.0, true
	events := []entities.UsageEvent{
		{ID: 101, AuthIndex: "account-a", APIGroupKey: f.keys[0].APIKey, Timestamp: f.start, Model: "unlisted-upstream-model", ModelAlias: &alias, ResponseServiceTier: "priority", InputTokens: 1000000, TotalTokens: 1000000, CostUSD: &priorityCost, CostAvailable: &available},
		{ID: 102, AuthIndex: "account-a", APIGroupKey: f.keys[1].APIKey, Timestamp: f.start.Add(time.Second), Model: "priced-model", Failed: true, InputTokens: 1000000, TotalTokens: 1000000, CostUSD: &standardCost, CostAvailable: &available},
		{ID: 103, AuthIndex: "account-a", APIGroupKey: f.keys[0].APIKey, Timestamp: f.end.Add(-time.Nanosecond), Model: "priced-model", Failed: true, InputTokens: 1000000, TotalTokens: 1000000, CostUSD: &standardCost, CostAvailable: &available},
		{ID: 104, AuthIndex: "account-a", APIGroupKey: "unknown-before", Timestamp: f.start.Add(-time.Nanosecond), Model: "unpriced", InputTokens: 1000000},
		{ID: 105, AuthIndex: "account-a", APIGroupKey: "unknown-at-exclusive-end", Timestamp: f.end, Model: "unpriced", InputTokens: 1000000},
		{ID: 106, AuthIndex: "account-b", APIGroupKey: f.keys[0].APIKey, Timestamp: f.start, Model: "priced-model", InputTokens: 1000000, TotalTokens: 1000000, CostUSD: &standardCost, CostAvailable: &available},
		{ID: 107, AuthIndex: "", APIGroupKey: "unknown-unattributed", Timestamp: f.start, Model: "unpriced", InputTokens: 1000000},
	}
	if err := f.db.Create(&events).Error; err != nil {
		t.Fatal(err)
	}
	// Same instant, deliberately different stored offset/fraction representation.
	if err := f.db.Model(&entities.UsageEvent{}).Where("id = ?", 102).
		UpdateColumn("timestamp", "2026-05-01T08:00:01.500000000+08:00").Error; err != nil {
		t.Fatal(err)
	}
	columns := entities.UsageEventStorageColumns
	if err := f.db.Exec("INSERT INTO usage_events_archive (" + columns + ") SELECT " + columns + " FROM usage_events WHERE id IN (101, 102)").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&entities.UsageEvent{}, 102).Error; err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *billingFixture) close(t *testing.T) {
	t.Helper()
	if f.readDB != nil && f.readDB != f.db {
		db, err := f.readDB.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		f.readDB = nil
	}
	if f.db != nil {
		db, err := f.db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		f.db = nil
	}
}

func TestBillingExactWindowStoredCostsAndSnapshots(t *testing.T) {
	f := newBillingFixture(t)
	ctx := context.Background()
	f.request.FeeNote = "subscription " + f.keys[0].APIKey
	bill, err := f.service.SaveBillingBill(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	if bill.Events != 3 || bill.TotalCostUSD != 4 || len(bill.Members) != 2 {
		t.Fatalf("wrong exact hot/archive usage: %+v", bill)
	}
	first, second := bill.Members[0], bill.Members[1]
	if first.APIKeyID != f.keys[0].ID || first.Requests != 2 || first.Success != 1 || first.Failure != 1 || first.TotalTokens != 2000000 || first.AmountCents != 75 || second.APIKeyID != f.keys[1].ID || second.Failure != 1 || second.AmountCents != 25 {
		t.Fatalf("alias collision/deleted key lost participant: %+v", bill.Members)
	}
	payload, err := json.Marshal(bill)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range f.keys {
		if strings.Contains(string(payload), key.APIKey) {
			t.Fatal("snapshot leaked a raw key")
		}
	}
	accounts, err := f.service.ListBillingAccounts(ctx)
	if err != nil || len(accounts) != 2 || accounts[1].AuthIndex != "account-b" {
		t.Fatalf("auth-file accounts should include deleted accounts but not providers: %+v, %v", accounts, err)
	}
	// Metadata and stored usage costs change, but listing retains the saved calculation.
	if err := f.db.Model(&entities.UsageIdentity{}).Where("identity = ?", "account-a").Updates(map[string]any{"name": "Renamed account", "plan_type": "new plan"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, model := range []any{&entities.UsageEvent{}, &entities.UsageEventArchive{}} {
		if err := f.db.Model(model).Where("auth_index = ?", "account-a").UpdateColumn("cost_usd", gorm.Expr("cost_usd * 2")).Error; err != nil {
			t.Fatal(err)
		}
	}
	saved, err := f.service.ListBillingBills(ctx, "account-a")
	if err != nil || len(saved) != 1 || !reflect.DeepEqual(saved[0], bill) {
		t.Fatalf("live metadata/usage costs changed the snapshot: %+v, %v", saved, err)
	}
	f.request.Fee = "2.50"
	recalculated, err := f.service.SaveBillingBill(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	if recalculated.ID != bill.ID || recalculated.TotalCostUSD != 8 || recalculated.Account != "Renamed account" || recalculated.FeeCents != 250 || !recalculated.WindowStart.Equal(f.start) || !recalculated.WindowEnd.Equal(f.end) {
		t.Fatalf("explicit replacement did not retain identity or update calculation: %+v", recalculated)
	}
	f.close(t)
	f.db, f.readDB, err = repository.OpenDatabasePools(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.service = NewBillingService(f.db)
	reloaded, err := f.service.ListBillingBills(ctx, "account-a")
	if err != nil || len(reloaded) != 1 || !reflect.DeepEqual(reloaded[0], recalculated) {
		t.Fatalf("restart did not restore the canonical snapshot without live prices: %+v, %v", reloaded, err)
	}
	if err := f.service.DeleteBillingBill(ctx, recalculated.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.service.DeleteBillingBill(ctx, recalculated.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("second delete should be missing: %v", err)
	}
	empty, err := f.service.ListBillingBills(ctx, "account-a")
	if err != nil || len(empty) != 0 {
		t.Fatalf("delete did not persist: %+v %v", empty, err)
	}
}

func TestBillingContinuesAcrossCredentialReplacement(t *testing.T) {
	f := newBillingFixture(t)
	ctx := context.Background()
	original, err := f.service.SaveBillingBill(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	accountID := "stable-subscription-account"
	if err := f.db.Model(&entities.UsageIdentity{}).Where("identity = ?", "account-a").
		Updates(map[string]any{"provider": "codex", "account_id": accountID, "is_deleted": true}).Error; err != nil {
		t.Fatal(err)
	}
	identities := []entities.UsageIdentity{
		{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "account-a-new", Name: "Renewed Account A", Provider: "codex", AccountID: &accountID, ActiveStart: &f.end},
		{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "other-provider", Name: "Renewed Account A", Provider: "other", AccountID: &accountID},
		{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "unidentified", Name: "Renewed Account A", Provider: "codex"},
	}
	if err := f.db.Create(&identities).Error; err != nil {
		t.Fatal(err)
	}
	accounts, err := f.service.ListBillingAccounts(ctx)
	if err != nil || len(accounts) != 4 {
		t.Fatalf("replacement should share one account without merging other providers or names: %+v %v", accounts, err)
	}
	var linked dto.BillingAccount
	for _, account := range accounts {
		if account.AuthIndex == "account-a" {
			linked = account
		}
		if account.AuthIndex == "account-a-new" {
			t.Fatal("replacement appeared as a separate billing account")
		}
	}
	if linked.Name != "Renewed Account A" || linked.ActiveStart == nil || !linked.ActiveStart.Equal(f.end) {
		t.Fatalf("linked account lost current credential metadata: %+v", linked)
	}
	saved, err := f.service.ListBillingBills(ctx, "account-a-new")
	if err != nil || len(saved) != 1 || !reflect.DeepEqual(saved[0], original) {
		t.Fatalf("replacement did not retain the original snapshot: %+v %v", saved, err)
	}
	if err := f.db.Delete(&entities.UsageEvent{}, 105).Error; err != nil {
		t.Fatal(err)
	}
	one, three, available := 1.0, 3.0, true
	events := []entities.UsageEvent{
		{ID: 201, AuthIndex: "account-a", APIGroupKey: f.keys[0].APIKey, Timestamp: f.end, CostUSD: &one, CostAvailable: &available},
		{ID: 202, AuthIndex: "account-a-new", APIGroupKey: f.keys[1].APIKey, Timestamp: f.end.Add(time.Second), CostUSD: &three, CostAvailable: &available},
		{ID: 203, AuthIndex: "other-provider", APIGroupKey: "not-a-participant", Timestamp: f.end},
		{ID: 204, AuthIndex: "unidentified", APIGroupKey: "not-a-participant", Timestamp: f.end},
	}
	if err := f.db.Create(&events).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Exec("INSERT INTO usage_events_archive (" + entities.UsageEventStorageColumns + ") SELECT " + entities.UsageEventStorageColumns + " FROM usage_events WHERE id = 201").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&entities.UsageEvent{}, 201).Error; err != nil {
		t.Fatal(err)
	}
	request := f.request
	request.AuthIndex, request.Cycle, request.Fee = "account-a-new", 2, "4.00"
	request.WindowStart = f.end.Format(time.RFC3339Nano)
	request.WindowEnd = f.end.Add(2 * time.Second).Format(time.RFC3339Nano)
	bill, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || bill.AuthIndex != "account-a" || bill.Cycle != 2 || bill.Events != 2 || bill.TotalCostUSD != 4 {
		t.Fatalf("new cycle omitted old/archive or replacement usage: %+v %v", bill, err)
	}
	amounts := make(map[int64]int64)
	for _, member := range bill.Members {
		amounts[member.APIKeyID] = member.AmountCents
	}
	if len(bill.Members) != 2 || amounts[f.keys[0].ID] != 100 || amounts[f.keys[1].ID] != 300 {
		t.Fatalf("linked account allocations changed: %+v", bill.Members)
	}
	for _, authIndex := range []string{"account-a", "account-a-new"} {
		listed, err := f.service.ListBillingBills(ctx, authIndex)
		if err != nil || len(listed) != 2 || listed[0].ID != bill.ID || !reflect.DeepEqual(listed[1], original) {
			t.Fatalf("%s did not continue the original cycles unchanged: %+v %v", authIndex, listed, err)
		}
	}
	request.Cycle = 3
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, repository.ErrBillingOverlap) {
		t.Fatalf("replacement bypassed linked account overlap protection: %v", err)
	}
	request = f.request
	request.AuthIndex = "account-a-new"
	request.Fee = "2.00"
	updated, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || updated.ID != original.ID || updated.AuthIndex != original.AuthIndex || updated.FeeCents != 200 {
		t.Fatalf("explicit recalculation created a duplicate original cycle: %+v %v", updated, err)
	}
}

func TestBillingFailurePreservesOldBillAndIsolatesCycles(t *testing.T) {
	f := newBillingFixture(t)
	ctx := context.Background()
	bill, err := f.service.SaveBillingBill(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	zeroCost, available, unavailable := 0.0, true, false
	for _, bad := range []struct {
		name, key string
		cost      *float64
		available *bool
	}{
		{"unknown member", "unknown-participant", &zeroCost, &available},
		{"unavailable cost", f.keys[0].APIKey, &zeroCost, &unavailable},
		{"missing cost", f.keys[0].APIKey, nil, &available},
		{"missing availability", f.keys[0].APIKey, &zeroCost, nil},
	} {
		t.Run(bad.name, func(t *testing.T) {
			event := entities.UsageEvent{AuthIndex: "account-a", APIGroupKey: bad.key, Timestamp: f.start.Add(time.Second), InputTokens: 1, CostUSD: bad.cost, CostAvailable: bad.available}
			if err := f.db.Create(&event).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := f.service.SaveBillingBill(ctx, f.request); !errors.Is(err, ErrBillingIncomplete) {
				t.Fatalf("expected fail closed, got %v", err)
			}
			if err := f.db.Delete(&event).Error; err != nil {
				t.Fatal(err)
			}
			saved, err := f.service.ListBillingBills(ctx, "account-a")
			if err != nil || len(saved) != 1 || !reflect.DeepEqual(saved[0], bill) {
				t.Fatalf("failed recalculation replaced old bill: %+v %v", saved, err)
			}
		})
	}
	request := f.request
	request.Cycle = 2
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, repository.ErrBillingOverlap) {
		t.Fatalf("overlap accepted: %v", err)
	}
	request.AuthIndex = "account-b"
	other, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || other.Events != 1 || other.TotalCostUSD != 1 || other.ID == bill.ID {
		t.Fatalf("cross-account isolation: %+v %v", other, err)
	}
	request = f.request
	request.WindowStart, request.WindowEnd = "2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z"
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, ErrBillingIncomplete) {
		t.Fatalf("zero-use window accepted: %v", err)
	}
	request.AuthIndex = "absent"
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing account accepted: %v", err)
	}
	// Touching endpoints are not overlaps, and nanos remain authoritative.
	if err := f.db.Delete(&entities.UsageEvent{}, 105).Error; err != nil {
		t.Fatal(err)
	}
	cost := 1.0
	event := entities.UsageEvent{AuthIndex: "account-a", APIGroupKey: f.keys[0].APIKey, Model: "priced-model", Timestamp: f.end, InputTokens: 1000000, TotalTokens: 1000000, CostUSD: &cost, CostAvailable: &available}
	if err := f.db.Create(&event).Error; err != nil {
		t.Fatal(err)
	}
	request = f.request
	request.Cycle, request.WindowStart, request.WindowEnd = 2, f.end.Format(time.RFC3339Nano), f.end.Add(time.Second).Format(time.RFC3339Nano)
	adjacent, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || adjacent.Events != 1 {
		t.Fatalf("touching window rejected: %+v %v", adjacent, err)
	}
	listed, err := f.service.ListBillingBills(ctx, "account-a")
	if err != nil || len(listed) != 2 || listed[0].Cycle != 2 || !reflect.DeepEqual(listed[1], bill) {
		t.Fatalf("cycle order/isolation: %+v %v", listed, err)
	}
	if err := f.db.Where("identity = ?", "account-b").Delete(&entities.UsageIdentity{}).Error; err != nil {
		t.Fatal(err)
	}
	accounts, err := f.service.ListBillingAccounts(ctx)
	if err != nil || len(accounts) != 2 || accounts[1].Name != "Account B" {
		t.Fatalf("removed identity hid historical account: %+v %v", accounts, err)
	}
}

func TestBillingExclusionsPreserveUsageAndRemainScopedToSavedCycle(t *testing.T) {
	f := newBillingFixture(t)
	ctx := context.Background()
	original, err := f.service.SaveBillingBill(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	var oldSnapshot entities.BillingBill
	if err := f.db.First(&oldSnapshot, original.ID).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(oldSnapshot.SnapshotJSON, "excluded_event_ids") {
		t.Fatal("empty exclusion list changed the old snapshot wire format")
	}
	oldBills, err := f.service.ListBillingBills(ctx, f.request.AuthIndex)
	if err != nil || len(oldBills) != 1 || !reflect.DeepEqual(oldBills[0], original) {
		t.Fatalf("existing snapshot without exclusion IDs did not load: %+v %v", oldBills, err)
	}
	available, cost := true, 10.0
	unknown := []entities.UsageEvent{
		{ID: 111, AuthIndex: "account-a", APIGroupKey: "custom-unmatched-first", Timestamp: f.start, Model: "missing-price"},
		{ID: 112, AuthIndex: "account-a", APIGroupKey: "custom-unmatched-second", Timestamp: f.start, Model: "priced", CostUSD: &cost, CostAvailable: &available},
	}
	if err := f.db.Create(&unknown).Error; err != nil {
		t.Fatal(err)
	}
	request := f.request
	request.ExcludedEventIDs = []int64{111}
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, ErrBillingIncomplete) {
		t.Fatalf("unselected unknown event did not prevent save: %v", err)
	}
	for _, id := range []int64{101, 104, 105, 106, 107, 999} {
		t.Run(fmt.Sprint(id), func(t *testing.T) {
			request.ExcludedEventIDs = []int64{111, 112, id}
			if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, ErrBillingInvalidInput) {
				t.Fatalf("invalid exclusion was not rejected: %v", err)
			}
		})
	}
	request.ExcludedEventIDs = []int64{112, 111}
	saved, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || saved.ID != original.ID || !reflect.DeepEqual(saved.ExcludedEventIDs, []int64{111, 112}) || saved.Events != 3 || saved.TotalCostUSD != 4 {
		t.Fatalf("wrong bill after excluding selected events: %+v %v", saved, err)
	}
	var usageCount int64
	if err := f.db.Model(&entities.UsageEvent{}).Where("id IN ?", []int64{111, 112}).Count(&usageCount).Error; err != nil || usageCount != 2 {
		t.Fatalf("exclusions modified raw events: count=%d err=%v", usageCount, err)
	}
	listed, err := f.service.ListBillingBills(ctx, request.AuthIndex)
	if err != nil || len(listed) != 1 || !reflect.DeepEqual(listed[0], saved) {
		t.Fatalf("saved exclusions did not round trip: %+v %v", listed, err)
	}
	columns := entities.UsageEventStorageColumns
	if err := f.db.Exec("INSERT INTO usage_events_archive (" + columns + ") SELECT " + columns + " FROM usage_events WHERE id = 112").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&entities.UsageEvent{}, 112).Error; err != nil {
		t.Fatal(err)
	}

	// A known member with missing cost may not be newly selected even if the
	// same member's event can retain an exclusion that predates the key sync.
	for _, event := range unknown {
		if err := f.db.Create(&entities.CPAAPIKey{APIKey: event.APIGroupKey}).Error; err != nil {
			t.Fatal(err)
		}
	}
	withoutCost := entities.UsageEvent{ID: 113, AuthIndex: "account-a", APIGroupKey: f.keys[0].APIKey, Timestamp: f.start, Model: "missing-price"}
	if err := f.db.Create(&withoutCost).Error; err != nil {
		t.Fatal(err)
	}
	request.ExcludedEventIDs = []int64{111, 112, 113}
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, ErrBillingInvalidInput) {
		t.Fatalf("known member without cost could be newly excluded: %v", err)
	}
	if err := f.db.Delete(&withoutCost).Error; err != nil {
		t.Fatal(err)
	}

	request.ExcludedEventIDs = nil
	request.Fee = "2.01"
	recalculated, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || recalculated.ID != saved.ID || recalculated.FeeCents != 201 || !reflect.DeepEqual(recalculated.ExcludedEventIDs, []int64{111, 112}) || recalculated.Events != 3 || recalculated.TotalCostUSD != 4 {
		t.Fatalf("omitted list did not retain and recalculate the saved exclusions: %+v %v", recalculated, err)
	}
	candidates := dto.BillingExclusionCandidatesRequest{AuthIndex: request.AuthIndex, Cycle: request.Cycle, WindowStart: request.WindowStart, WindowEnd: request.WindowEnd}
	page, err := f.service.ListBillingExclusionCandidates(ctx, candidates)
	if err != nil || len(page.Events) != 2 || page.Events[0].ID != 111 || page.Events[0].CostUSD != nil || page.Events[1].ID != 112 || page.Events[1].CostUSD == nil || *page.Events[1].CostUSD != 10 {
		t.Fatalf("saved events should remain selectable after key sync: %+v %v", page, err)
	}
	candidates.Cycle++
	page, err = f.service.ListBillingExclusionCandidates(ctx, candidates)
	if err != nil || len(page.Events) != 0 || page.Events == nil {
		t.Fatalf("saved selections leaked to another cycle: %+v %v", page, err)
	}
	otherCycle := request
	otherCycle.Cycle++
	otherCycle.ExcludedEventIDs = []int64{111, 112}
	if _, err := f.service.SaveBillingBill(ctx, otherCycle); !errors.Is(err, ErrBillingInvalidInput) {
		t.Fatalf("another cycle reused the saved exception: %v", err)
	}
	narrower := request
	narrower.WindowStart = f.start.Add(time.Nanosecond).Format(time.RFC3339Nano)
	if _, err := f.service.SaveBillingBill(ctx, narrower); !errors.Is(err, ErrBillingInvalidInput) {
		t.Fatalf("out-of-window retained exclusions were ignored: %v", err)
	}
	if err := f.db.Delete(&entities.UsageEvent{}, 111).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.SaveBillingBill(ctx, request); !errors.Is(err, ErrBillingInvalidInput) {
		t.Fatalf("missing retained exclusion was silently ignored: %v", err)
	}
	if err := f.db.Create(&unknown[0]).Error; err != nil {
		t.Fatal(err)
	}

	if err := f.db.Model(&unknown[0]).Updates(map[string]any{"cost_usd": 2.0, "cost_available": true}).Error; err != nil {
		t.Fatal(err)
	}
	request.ExcludedEventIDs = []int64{}
	cleared, err := f.service.SaveBillingBill(ctx, request)
	if err != nil || cleared.ID != saved.ID || len(cleared.ExcludedEventIDs) != 0 || cleared.Events != 5 || cleared.TotalCostUSD != 16 {
		t.Fatalf("explicit empty list did not restore priced events: %+v %v", cleared, err)
	}
	listed, err = f.service.ListBillingBills(ctx, request.AuthIndex)
	if err != nil || len(listed) != 1 || !reflect.DeepEqual(listed[0], cleared) {
		t.Fatalf("empty exclusion list did not persist: %+v %v", listed, err)
	}
}

func TestBillingExclusionCandidatesPageAcrossHotAndArchive(t *testing.T) {
	f := newBillingFixture(t)
	ctx := context.Background()
	accountID := "stable-billing-account"
	if err := f.db.Model(&entities.UsageIdentity{}).Where("identity = ?", "account-a").
		Updates(map[string]any{"provider": "codex", "account_id": accountID}).Error; err != nil {
		t.Fatal(err)
	}
	replacement := entities.UsageIdentity{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "account-a-new", Provider: "codex", AccountID: &accountID}
	if err := f.db.Create(&replacement).Error; err != nil {
		t.Fatal(err)
	}
	unknown := make([]entities.UsageEvent, 0, 104)
	for id := int64(200); id <= 302; id++ {
		authIndex := "account-a"
		if id == 301 {
			authIndex = replacement.Identity
		}
		unknown = append(unknown, entities.UsageEvent{ID: id, AuthIndex: authIndex,
			Timestamp: f.end.Add(-time.Duration(id) * time.Nanosecond), Model: "candidate", TotalTokens: id})
	}
	unknown = append(unknown, entities.UsageEvent{ID: 303, AuthIndex: "account-b", Timestamp: f.start, Model: "other account"})
	if err := f.db.Create(&unknown).Error; err != nil {
		t.Fatal(err)
	}
	columns := entities.UsageEventStorageColumns
	if err := f.db.Exec("INSERT INTO usage_events_archive (" + columns + ") SELECT " + columns + " FROM usage_events WHERE id >= 200 AND id % 2 = 0").Error; err != nil {
		t.Fatal(err)
	}
	// Keep id 202 in both stores, with a known hot row winning over the
	// otherwise eligible archive copy.
	if err := f.db.Model(&entities.UsageEvent{}).Where("id = ?", 202).UpdateColumn("api_group_key", f.keys[0].APIKey).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Where("id >= 200 AND id % 2 = 0 AND id <> 202").Delete(&entities.UsageEvent{}).Error; err != nil {
		t.Fatal(err)
	}
	request := dto.BillingExclusionCandidatesRequest{AuthIndex: "account-a", Cycle: 1, WindowStart: f.request.WindowStart, WindowEnd: f.request.WindowEnd}
	page, err := f.service.ListBillingExclusionCandidates(ctx, request)
	if err != nil || len(page.Events) != 100 || page.NextCursor != 300 {
		t.Fatalf("wrong first page size/cursor: %d %d %v", len(page.Events), page.NextCursor, err)
	}
	for i, event := range page.Events {
		expectedID := 200 + int64(i)
		if expectedID >= 202 {
			expectedID++
		}
		if event.ID != expectedID || event.TotalTokens != expectedID {
			t.Fatalf("first page event %d: got %+v, want id and tokens %d", i, event, expectedID)
		}
	}
	request.AfterID = &page.NextCursor
	page, err = f.service.ListBillingExclusionCandidates(ctx, request)
	if err != nil || len(page.Events) != 2 || page.Events[0].ID != 301 || page.Events[1].ID != 302 || page.NextCursor != 0 {
		t.Fatalf("wrong terminal page: %+v %v", page, err)
	}
}

func TestBillingConcurrentOverlappingCyclesCannotBothSave(t *testing.T) {
	f := newBillingFixture(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, cycle := range []int64{1, 2} {
		go func(cycle int64) {
			request := f.request
			request.Cycle = cycle
			<-start
			_, err := f.service.SaveBillingBill(context.Background(), request)
			results <- err
		}(cycle)
	}
	close(start)
	successes, conflicts := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if errors.Is(err, repository.ErrBillingOverlap) {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent save failure: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("overlapping saves escaped transaction isolation: success=%d conflicts=%d", successes, conflicts)
	}
	bills, err := f.service.ListBillingBills(context.Background(), "account-a")
	if err != nil || len(bills) != 1 || bills[0].FeeCents != 100 {
		t.Fatalf("unexpected committed bills: %+v %v", bills, err)
	}
}

func TestBillingMigratesExistingDatabaseWithoutChangingUsage(t *testing.T) {
	f := newBillingFixture(t)
	if err := f.db.Migrator().DropTable(&entities.BillingBill{}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Exec("DROP INDEX idx_usage_archive_auth_index_timestamp").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Exec("DELETE FROM schema_migrations WHERE version = ?", "20260911_create_billing").Error; err != nil {
		t.Fatal(err)
	}
	f.close(t)
	var err error
	f.db, f.readDB, err = repository.OpenDatabasePools(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.service = NewBillingService(f.db)
	bill, err := f.service.SaveBillingBill(context.Background(), f.request)
	if err != nil || bill.Events != 3 || bill.TotalCostUSD != 4 {
		t.Fatalf("existing database migration lost usage: %+v %v", bill, err)
	}
	// DB uniqueness is a final defense independent of service-level reads.
	duplicate := entities.BillingBill{AuthIndex: bill.AuthIndex, Cycle: bill.Cycle, WindowStart: "x", WindowEnd: "y", SnapshotJSON: "{}"}
	if err := f.db.Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate account/cycle was accepted")
	}
	if got := fmt.Sprint(bill.Members[0].AmountCents, "/", bill.Members[1].AmountCents); got != "75/25" {
		t.Fatalf("migration changed allocations: %s", got)
	}
}
