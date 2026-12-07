package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"cpa-usage-keeper/internal/entities"
	"cpa-usage-keeper/internal/helper"
	"cpa-usage-keeper/internal/repository"
	"cpa-usage-keeper/internal/repository/dto"
	"cpa-usage-keeper/internal/timeutil"

	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

var (
	ErrBillingInvalidInput = errors.New("invalid billing input")
	ErrBillingIncomplete   = errors.New("billing data is incomplete")
	billingFeePattern      = regexp.MustCompile(`^[0-9]+(?:\.[0-9]{1,2})?$`)
	billingTimePattern     = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])$`)
	billingKeyPattern      = regexp.MustCompile(`(?i)\b(?:sk-|key-)[a-z0-9_./+=-]+`)
)

const billingMaxSafeInteger int64 = 9_007_199_254_740_991

type BillingProvider interface {
	ListBillingAccounts(context.Context) ([]dto.BillingAccount, error)
	ListBillingBills(context.Context, string) ([]dto.BillingBill, error)
	ListBillingExclusionCandidates(context.Context, dto.BillingExclusionCandidatesRequest) (dto.BillingExclusionCandidatesPage, error)
	SaveBillingBill(context.Context, dto.SaveBillingBillRequest) (dto.BillingBill, error)
	DeleteBillingBill(context.Context, int64) error
}

type billingService struct {
	db *gorm.DB
}

func NewBillingService(db *gorm.DB) BillingProvider {
	return &billingService{db: db}
}

type billingAccountGroup struct {
	identity    entities.UsageIdentity
	authIndices []string
}

func loadBillingAccountGroups(db *gorm.DB) (map[string]*billingAccountGroup, error) {
	identities, err := repository.ListBillingAccountIdentities(db)
	if err != nil {
		return nil, err
	}
	type accountKey struct {
		provider  string
		accountID string
	}
	byAccount := make(map[accountKey]*billingAccountGroup)
	byAuthIndex := make(map[string]*billingAccountGroup, len(identities))
	for _, identity := range identities {
		var group *billingAccountGroup
		key := accountKey{provider: identity.Provider}
		if identity.AccountID != nil {
			key.accountID = *identity.AccountID
		}
		if key.provider != "" && key.accountID != "" {
			group = byAccount[key]
		}
		if group == nil {
			group = &billingAccountGroup{identity: identity}
			if key.provider != "" && key.accountID != "" {
				byAccount[key] = group
			}
		} else if group.identity.IsDeleted || !identity.IsDeleted {
			// Prefer live credential metadata; within the same state use the newest identity.
			group.identity = identity
		}
		// Identities arrive oldest first, keeping the original billing account key.
		group.authIndices = append(group.authIndices, identity.Identity)
		byAuthIndex[identity.Identity] = group
	}
	return byAuthIndex, nil
}

func (s *billingService) ListBillingAccounts(ctx context.Context) ([]dto.BillingAccount, error) {
	accounts := []dto.BillingAccount{}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		groups, err := loadBillingAccountGroups(tx)
		if err != nil {
			return err
		}
		keys, err := repository.ListBillingAPIKeys(tx)
		if err != nil {
			return err
		}
		redact := billingRedactor(keys)
		for authIndex, group := range groups {
			if authIndex != group.authIndices[0] {
				continue
			}
			account := billingAccount(group.identity, redact)
			account.AuthIndex = authIndex
			accounts = append(accounts, account)
		}
		// A physically removed identity must not hide its saved bills. These
		// fallback names are already redacted snapshots, not live metadata.
		latest, err := repository.ListLatestBillingBills(tx)
		if err != nil {
			return err
		}
		for _, row := range latest {
			if _, exists := groups[row.AuthIndex]; exists {
				continue
			}
			bill, err := decodeBillingBill(row)
			if err != nil {
				return err
			}
			accounts = append(accounts, dto.BillingAccount{
				AuthIndex: bill.AuthIndex, Name: bill.Account, Alias: bill.Alias, Plan: bill.Plan,
			})
		}
		return nil
	})
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].AuthIndex < accounts[j].AuthIndex })
	return accounts, err
}

func (s *billingService) ListBillingBills(ctx context.Context, authIndex string) ([]dto.BillingBill, error) {
	if strings.TrimSpace(authIndex) == "" {
		return nil, fmt.Errorf("%w: auth_index is required", ErrBillingInvalidInput)
	}
	bills := []dto.BillingBill{}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		groups, err := loadBillingAccountGroups(tx)
		if err != nil {
			return err
		}
		group := groups[authIndex]
		authIndices := []string{authIndex}
		if group != nil {
			authIndices = group.authIndices
		}
		rows, err := repository.ListBillingBills(tx, authIndices)
		if err != nil {
			return err
		}
		if len(rows) == 0 && group == nil {
			return gorm.ErrRecordNotFound
		}
		for _, row := range rows {
			bill, err := decodeBillingBill(row)
			if err != nil {
				return err
			}
			bills = append(bills, bill)
		}
		return nil
	})
	return bills, err
}

func (s *billingService) ListBillingExclusionCandidates(ctx context.Context, request dto.BillingExclusionCandidatesRequest) (dto.BillingExclusionCandidatesPage, error) {
	const pageSize = 100
	start, end, err := validateBillingWindow(request.AuthIndex, request.Cycle, request.WindowStart, request.WindowEnd)
	if err != nil {
		return dto.BillingExclusionCandidatesPage{}, err
	}
	var afterID int64
	if request.AfterID != nil {
		afterID = *request.AfterID
		if !validBillingEventID(afterID) {
			return dto.BillingExclusionCandidatesPage{}, fmt.Errorf("%w: after_id must be a positive safe integer", ErrBillingInvalidInput)
		}
	}
	page := dto.BillingExclusionCandidatesPage{Events: make([]dto.BillingExclusionEvent, 0, pageSize)}
	pageFull := errors.New("billing exclusion candidate page full")
	err = s.db.WithContext(ctx).Clauses(dbresolver.Read).Transaction(func(tx *gorm.DB) error {
		groups, err := loadBillingAccountGroups(tx)
		if err != nil {
			return err
		}
		group := groups[request.AuthIndex]
		if group == nil {
			return gorm.ErrRecordNotFound
		}
		_, saved, err := loadBillingCycle(tx, group.authIndices, request.Cycle)
		if err != nil {
			return err
		}
		savedIDs := billingEventIDSet(saved)
		keys, err := repository.ListBillingAPIKeys(tx)
		if err != nil {
			return err
		}
		byKey := billingKeysByValue(keys)
		redact := billingRedactor(keys)
		err = repository.StreamBillingUsageByID(tx, group.authIndices, start, end, afterID, func(event entities.UsageEvent) error {
			if _, saved := savedIDs[event.ID]; !saved {
				if _, known := byKey[event.APIGroupKey]; known {
					return nil
				}
			}
			if len(page.Events) == pageSize {
				page.NextCursor = page.Events[pageSize-1].ID
				return pageFull
			}
			model := redact(event.Model)
			if event.APIGroupKey != "" {
				model = strings.ReplaceAll(model, event.APIGroupKey, helper.RedactSensitiveValue(event.APIGroupKey))
			}
			var cost *float64
			if event.CostUSD != nil && event.CostAvailable != nil && *event.CostAvailable &&
				!math.IsNaN(*event.CostUSD) && !math.IsInf(*event.CostUSD, 0) && *event.CostUSD >= 0 {
				cost = event.CostUSD
			}
			page.Events = append(page.Events, dto.BillingExclusionEvent{
				ID: event.ID, Timestamp: event.Timestamp.UTC(), Model: model,
				Failed: event.Failed, TotalTokens: event.TotalTokens, CostUSD: cost,
			})
			return nil
		})
		if errors.Is(err, pageFull) {
			return nil
		}
		return err
	})
	return page, err
}

func (s *billingService) SaveBillingBill(ctx context.Context, request dto.SaveBillingBillRequest) (dto.BillingBill, error) {
	start, end, fee, err := validateBillingRequest(request)
	if err != nil {
		return dto.BillingBill{}, err
	}
	excluded := slices.Clone(request.ExcludedEventIDs)
	for _, id := range excluded {
		if !validBillingEventID(id) {
			return dto.BillingBill{}, fmt.Errorf("%w: excluded_event_ids must contain positive safe integer event IDs", ErrBillingInvalidInput)
		}
	}
	slices.Sort(excluded)
	excluded = slices.Compact(excluded)
	if len(excluded) == 0 {
		excluded = nil
	}
	var bill dto.BillingBill
	err = s.db.WithContext(ctx).Clauses(dbresolver.Write).Transaction(func(tx *gorm.DB) error {
		groups, err := loadBillingAccountGroups(tx)
		if err != nil {
			return err
		}
		group := groups[request.AuthIndex]
		if group == nil {
			return gorm.ErrRecordNotFound
		}
		existing, saved, err := loadBillingCycle(tx, group.authIndices, request.Cycle)
		if err != nil {
			return err
		}
		selected := excluded
		if request.ExcludedEventIDs == nil {
			selected = saved
		}
		keys, err := repository.ListBillingAPIKeys(tx)
		if err != nil {
			return err
		}
		redact := billingRedactor(keys)
		account := billingAccount(group.identity, redact)
		members, events, total, err := calculateBillingUsage(tx, keys, redact, group.authIndices, start, end, fee, selected, saved)
		if err != nil {
			return err
		}
		bill = dto.BillingBill{
			AuthIndex: group.authIndices[0], Cycle: request.Cycle, WindowStart: start, WindowEnd: end,
			BillingSnapshot: dto.BillingSnapshot{
				Account: account.Name, Alias: account.Alias, Plan: account.Plan,
				FeeCents: fee, FeeNote: redact(request.FeeNote), CalculatedAt: time.Now().UTC(),
				Events: events, TotalCostUSD: total, Members: members,
				ExcludedEventIDs: selected,
			},
		}
		payload, err := json.Marshal(bill.BillingSnapshot)
		if err != nil {
			return err
		}
		row := entities.BillingBill{
			AuthIndex: bill.AuthIndex, Cycle: request.Cycle,
			WindowStart: timeutil.FormatSortableStorageTime(start), WindowEnd: timeutil.FormatSortableStorageTime(end),
			SnapshotJSON: string(payload),
		}
		if err := repository.SaveBillingBillSnapshot(tx, group.authIndices, existing, &row); err != nil {
			return err
		}
		bill.ID, bill.AuthIndex = row.ID, row.AuthIndex
		return nil
	})
	if err != nil {
		return dto.BillingBill{}, err
	}
	return bill, nil
}

func (s *billingService) DeleteBillingBill(ctx context.Context, id int64) error {
	if id <= 0 || id > billingMaxSafeInteger {
		return fmt.Errorf("%w: invalid bill id", ErrBillingInvalidInput)
	}
	return repository.DeleteBillingBill(s.db.WithContext(ctx), id)
}

func validateBillingRequest(request dto.SaveBillingBillRequest) (time.Time, time.Time, int64, error) {
	start, end, err := validateBillingWindow(request.AuthIndex, request.Cycle, request.WindowStart, request.WindowEnd)
	if err != nil {
		return time.Time{}, time.Time{}, 0, err
	}
	invalid := func(message string) (time.Time, time.Time, int64, error) {
		return time.Time{}, time.Time{}, 0, fmt.Errorf("%w: %s", ErrBillingInvalidInput, message)
	}
	if !billingFeePattern.MatchString(request.Fee) {
		return invalid("fee must be a positive yuan decimal with at most two decimal places")
	}
	parts := strings.SplitN(request.Fee, ".", 2)
	yuan, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || yuan > 999_999_999 {
		return invalid("fee must not exceed 999999999.99 yuan")
	}
	cents := yuan * 100
	if len(parts) == 2 {
		fraction := parts[1]
		if len(fraction) == 1 {
			fraction += "0"
		}
		value, _ := strconv.ParseInt(fraction, 10, 64)
		cents += value
	}
	if cents <= 0 {
		return invalid("fee must be greater than zero")
	}
	return start, end, cents, nil
}

func validateBillingWindow(authIndex string, cycle int64, windowStart, windowEnd string) (time.Time, time.Time, error) {
	invalid := func(message string) (time.Time, time.Time, error) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: %s", ErrBillingInvalidInput, message)
	}
	if strings.TrimSpace(authIndex) == "" || cycle <= 0 || cycle > billingMaxSafeInteger {
		return invalid("auth_index and a positive safe integer cycle are required")
	}
	if !billingTimePattern.MatchString(windowStart) || !billingTimePattern.MatchString(windowEnd) {
		return invalid("window timestamps must be RFC3339 with seconds and timezone")
	}
	start, startErr := time.Parse(time.RFC3339Nano, windowStart)
	end, endErr := time.Parse(time.RFC3339Nano, windowEnd)
	if startErr != nil || endErr != nil || !start.Before(end) {
		return invalid("window_end must be after a valid window_start (exclusive end)")
	}
	start, end = start.UTC(), end.UTC()
	if start.Year() < 0 || end.Year() > 9999 {
		return invalid("window is outside the RFC3339 UTC range")
	}
	return start, end, nil
}

func loadBillingCycle(tx *gorm.DB, authIndices []string, cycle int64) (*entities.BillingBill, []int64, error) {
	existing, err := repository.FindBillingBillForCycle(tx, authIndices, cycle)
	if err != nil || existing == nil {
		return nil, nil, err
	}
	bill, err := decodeBillingBill(*existing)
	if err != nil {
		return nil, nil, err
	}
	return existing, bill.ExcludedEventIDs, nil
}

func validBillingEventID(id int64) bool {
	return id > 0 && id <= billingMaxSafeInteger
}

func billingEventIDSet(ids []int64) map[int64]struct{} {
	set := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

func decodeBillingBill(row entities.BillingBill) (dto.BillingBill, error) {
	bill := dto.BillingBill{ID: row.ID, AuthIndex: row.AuthIndex, Cycle: row.Cycle}
	var err error
	bill.WindowStart, err = time.Parse(time.RFC3339Nano, row.WindowStart)
	if err != nil {
		return dto.BillingBill{}, fmt.Errorf("decode billing window: %w", err)
	}
	bill.WindowEnd, err = time.Parse(time.RFC3339Nano, row.WindowEnd)
	if err != nil {
		return dto.BillingBill{}, fmt.Errorf("decode billing window: %w", err)
	}
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &bill.BillingSnapshot); err != nil {
		return dto.BillingBill{}, fmt.Errorf("decode billing snapshot: %w", err)
	}
	for _, id := range bill.ExcludedEventIDs {
		if !validBillingEventID(id) {
			return dto.BillingBill{}, errors.New("decode billing snapshot: invalid excluded event ID")
		}
	}
	return bill, nil
}

func billingAccount(identity entities.UsageIdentity, redact func(string) string) dto.BillingAccount {
	name := strings.TrimSpace(identity.Name)
	if name == "" {
		name = identity.Identity
	}
	account := dto.BillingAccount{
		AuthIndex: identity.Identity, Name: redact(name), ActiveStart: identity.ActiveStart, ActiveUntil: identity.ActiveUntil,
	}
	if identity.Alias != nil {
		account.Alias = redact(*identity.Alias)
	}
	if identity.PlanType != nil {
		account.Plan = redact(*identity.PlanType)
	}
	return account
}

func billingRedactor(keys []entities.CPAAPIKey) func(string) string {
	// Longest keys first prevents a short known key from exposing the remainder
	// of a longer key. A Replacer does not recursively rewrite masked output.
	secrets := make([]string, 0, len(keys))
	for _, key := range keys {
		if key.APIKey != "" {
			secrets = append(secrets, key.APIKey)
		}
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	pairs := make([]string, 0, len(secrets)*2)
	for _, secret := range secrets {
		pairs = append(pairs, secret, helper.RedactSensitiveValue(secret))
	}
	replacer := strings.NewReplacer(pairs...)
	return func(value string) string {
		value = billingKeyPattern.ReplaceAllStringFunc(value, helper.RedactSensitiveValue)
		return replacer.Replace(value)
	}
}

type billingAccumulator struct {
	member       dto.BillingMember
	cost         float64
	compensation float64
	costUnits    int64
}

func billingKeysByValue(keys []entities.CPAAPIKey) map[string]entities.CPAAPIKey {
	byKey := make(map[string]entities.CPAAPIKey, len(keys))
	for _, key := range keys {
		if key.APIKey != "" {
			byKey[key.APIKey] = key
		}
	}
	return byKey
}

func calculateBillingUsage(tx *gorm.DB, keys []entities.CPAAPIKey, redact func(string) string, authIndices []string, start, end time.Time, fee int64, selected, saved []int64) ([]dto.BillingMember, int64, float64, error) {
	byKey := billingKeysByValue(keys)
	pending := billingEventIDSet(selected)
	savedIDs := billingEventIDSet(saved)
	byMember := make(map[int64]*billingAccumulator)
	var events int64
	addUsage := func(event entities.UsageEvent, key entities.CPAAPIKey, known bool) error {
		if !known || key.ID <= 0 || key.ID > billingMaxSafeInteger {
			return fmt.Errorf("%w: an event has no known participant API key; sync key metadata before saving", ErrBillingIncomplete)
		}
		if event.CostUSD == nil || event.CostAvailable == nil || !*event.CostAvailable {
			return fmt.Errorf("%w: an event has no available stored cost; configure prices and recalculate usage costs before saving", ErrBillingIncomplete)
		}
		cost := *event.CostUSD
		if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return fmt.Errorf("%w: invalid stored usage cost", ErrBillingIncomplete)
		}
		member := byMember[key.ID]
		if member == nil {
			member = &billingAccumulator{member: dto.BillingMember{APIKeyID: key.ID, Name: redact(helper.CPAAPIKeyDisplayName(key))}}
			byMember[key.ID] = member
		}
		for _, counter := range []struct {
			target *int64
			value  int64
		}{
			{&events, 1}, {&member.member.Requests, 1},
			{&member.member.TotalTokens, event.TotalTokens}, {&member.member.InputTokens, event.InputTokens},
			{&member.member.OutputTokens, event.OutputTokens}, {&member.member.ReasoningTokens, event.ReasoningTokens},
			{&member.member.CacheReadTokens, event.CacheReadTokens},
		} {
			if counter.value < 0 || *counter.target > billingMaxSafeInteger-counter.value {
				return fmt.Errorf("%w: token or request counters exceed the supported exact range", ErrBillingIncomplete)
			}
			*counter.target += counter.value
		}
		if event.Failed {
			member.member.Failure++
		} else {
			member.member.Success++
		}
		// Compensated summation avoids a large history's accumulation drift
		// before the agreed per-member four-decimal weighting quantization.
		increment := cost - member.compensation
		total := member.cost + increment
		member.compensation = (total - member.cost) - increment
		member.cost = total
		return nil
	}
	var usageErr error
	err := repository.StreamBillingUsage(tx, authIndices, start, end, func(event entities.UsageEvent) error {
		key, known := byKey[event.APIGroupKey]
		if _, excluded := pending[event.ID]; excluded {
			if _, previouslySaved := savedIDs[event.ID]; known && !previouslySaved {
				return fmt.Errorf("%w: event %d matches a billing participant and cannot be newly excluded", ErrBillingInvalidInput, event.ID)
			}
			delete(pending, event.ID)
		} else if usageErr == nil {
			usageErr = addUsage(event, key, known)
		}
		// If any submitted ID is still pending, keep checking scope even when
		// another event already prevents calculation.
		if len(pending) == 0 {
			return usageErr
		}
		return nil
	})
	if err != nil {
		return nil, 0, 0, err
	}
	for _, id := range selected {
		if _, missing := pending[id]; missing {
			return nil, 0, 0, fmt.Errorf("%w: excluded event %d does not exist in this account and billing window", ErrBillingInvalidInput, id)
		}
	}
	members := make([]billingAccumulator, 0, len(byMember))
	for _, member := range byMember {
		members = append(members, *member)
	}
	allocated, total, err := allocateBillingFee(members, fee)
	return allocated, events, total, err
}

func allocateBillingFee(members []billingAccumulator, fee int64) ([]dto.BillingMember, float64, error) {
	var totalUnits int64
	for i := range members {
		units := math.RoundToEven(members[i].cost * 10_000)
		if math.IsNaN(units) || math.IsInf(units, 0) || units < 0 || units > float64(billingMaxSafeInteger) {
			return nil, 0, fmt.Errorf("%w: usage cost exceeds the supported exact range", ErrBillingIncomplete)
		}
		members[i].costUnits = int64(units)
		if totalUnits > billingMaxSafeInteger-members[i].costUnits {
			return nil, 0, fmt.Errorf("%w: total usage cost exceeds the supported exact range", ErrBillingIncomplete)
		}
		totalUnits += members[i].costUnits
	}
	if totalUnits <= 0 {
		return nil, 0, fmt.Errorf("%w: no positive priced usage in this account window", ErrBillingIncomplete)
	}
	sort.Slice(members, func(i, j int) bool {
		if members[i].costUnits != members[j].costUnits {
			return members[i].costUnits > members[j].costUnits
		}
		return members[i].member.APIKeyID < members[j].member.APIKeyID
	})
	result := make([]dto.BillingMember, len(members))
	var numerator, denominator, quotient, remainder, multiplier big.Int
	denominator.SetInt64(totalUnits)
	multiplier.SetInt64(fee)
	var allocated int64
	for i := range members {
		member := members[i].member
		member.CostUSD = float64(members[i].costUnits) / 10_000
		member.Share = float64(members[i].costUnits) / float64(totalUnits)
		// Exact integer weights and half-even cents avoid binary-float penny
		// drift. Reused big.Int values avoid overflow in fee * weight.
		numerator.SetInt64(members[i].costUnits)
		numerator.Mul(&numerator, &multiplier)
		quotient.QuoRem(&numerator, &denominator, &remainder)
		remainder.Lsh(&remainder, 1)
		member.AmountCents = quotient.Int64()
		comparison := remainder.Cmp(&denominator)
		if comparison > 0 || (comparison == 0 && member.AmountCents%2 != 0) {
			member.AmountCents++
		}
		allocated += member.AmountCents
		result[i] = member
	}
	residual := fee - allocated
	if result[0].AmountCents+residual < 0 {
		return nil, 0, fmt.Errorf("%w: fee is too small to apply rounding residual to the highest-cost participant without a negative amount", ErrBillingIncomplete)
	}
	result[0].AmountCents += residual
	return result, float64(totalUnits) / 10_000, nil
}
