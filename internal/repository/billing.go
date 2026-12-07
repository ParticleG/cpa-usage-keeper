package repository

import (
	"errors"
	"fmt"
	"time"

	"cpa-usage-keeper/internal/entities"

	"gorm.io/gorm"
)

var ErrBillingOverlap = errors.New("billing window overlaps another cycle for this account")

func ListBillingAccountIdentities(db *gorm.DB) ([]entities.UsageIdentity, error) {
	rows := []entities.UsageIdentity{}
	err := db.Where("auth_type = ? AND identity <> ''", entities.UsageIdentityAuthTypeCredential).
		Order("id asc").Find(&rows).Error
	return rows, err
}

func ListBillingAPIKeys(db *gorm.DB) ([]entities.CPAAPIKey, error) {
	// Deleted keys remain valid historical participants; aliases never identify a member.
	rows := []entities.CPAAPIKey{}
	err := db.Select("id, api_key, display_key, key_alias").Order("id asc").Find(&rows).Error
	return rows, err
}

func ListBillingBills(db *gorm.DB, authIndices []string) ([]entities.BillingBill, error) {
	rows := []entities.BillingBill{}
	err := db.Where("auth_index IN ?", authIndices).Order("cycle desc").Find(&rows).Error
	return rows, err
}

func ListLatestBillingBills(db *gorm.DB) ([]entities.BillingBill, error) {
	rows := []entities.BillingBill{}
	err := db.Raw(`SELECT b.* FROM billing_bills b
		WHERE NOT EXISTS (SELECT 1 FROM billing_bills newer
			WHERE newer.auth_index = b.auth_index AND newer.cycle > b.cycle)
		ORDER BY b.auth_index`).Scan(&rows).Error
	return rows, err
}

// FindBillingBillForCycle finds the existing snapshot across linked credentials.
func FindBillingBillForCycle(tx *gorm.DB, authIndices []string, cycle int64) (*entities.BillingBill, error) {
	var rows []entities.BillingBill
	if err := tx.Where("auth_index IN ? AND cycle = ?", authIndices, cycle).Limit(2).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) > 1 {
		return nil, fmt.Errorf("%w: linked credentials have multiple saved bills for cycle %d", ErrBillingOverlap, cycle)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// SaveBillingBillSnapshot requires the caller's transaction to include the existing
// cycle lookup and usage calculation. Overlap validation and replacement share it.
func SaveBillingBillSnapshot(tx *gorm.DB, authIndices []string, existing, row *entities.BillingBill) error {
	var overlaps int64
	if err := tx.Model(&entities.BillingBill{}).
		Where("auth_index IN ? AND cycle <> ? AND window_start < ? AND window_end > ?",
			authIndices, row.Cycle, row.WindowEnd, row.WindowStart).Count(&overlaps).Error; err != nil {
		return err
	}
	if overlaps != 0 {
		return ErrBillingOverlap
	}
	if existing != nil {
		row.ID, row.AuthIndex = existing.ID, existing.AuthIndex
		return tx.Model(existing).Select("window_start", "window_end", "snapshot_json").Updates(row).Error
	}
	return tx.Create(row).Error
}

func DeleteBillingBill(db *gorm.DB, id int64) error {
	result := db.Delete(&entities.BillingBill{}, id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// StreamBillingUsage reads all credentials of one account and bounded calendar candidates.
// Stored timestamps have variable fractions/offsets, so SQL's lexical range is
// only a conservative index filter; Go performs the authoritative [start,end)
// instant comparison without SQLite's millisecond rounding. A one-day margin
// covers every RFC3339 offset, including DST and historical project TZ changes.
// The caller holds one transaction across both hot and archive reads. Archive
// IDs are copied from hot IDs; hot wins if an ID exists in both tables.
func StreamBillingUsage(tx *gorm.DB, authIndices []string, start, end time.Time, visit func(entities.UsageEvent) error) error {
	hot, archive := billingUsageQueries(tx, authIndices, start, end)
	const columns = `id, api_group_key, timestamp, failed, input_tokens, output_tokens,
		reasoning_tokens, cache_read_tokens, total_tokens, cost_usd, cost_available`
	for _, source := range []*gorm.DB{hot, archive} {
		query := source.Select(columns).Order("timestamp asc, id asc")
		if err := streamBillingRows(tx, query, start, end, visit); err != nil {
			return err
		}
	}
	return nil
}

// StreamBillingUsageByID visits events in global ID order, so callers can filter
// exact billing candidates and stop after a full page across both stores.
func StreamBillingUsageByID(tx *gorm.DB, authIndices []string, start, end time.Time, afterID int64, visit func(entities.UsageEvent) error) error {
	hot, archive := billingUsageQueries(tx, authIndices, start, end)
	const columns = "id, api_group_key, timestamp, model, failed, total_tokens, cost_usd, cost_available"
	query := tx.Raw("? UNION ALL ? ORDER BY id ASC",
		hot.Select(columns).Where("id > ?", afterID),
		archive.Select(columns).Where("id > ?", afterID))
	return streamBillingRows(tx, query, start, end, visit)
}

func billingUsageQueries(tx *gorm.DB, authIndices []string, start, end time.Time) (hot, archive *gorm.DB) {
	lower := start.UTC().Add(-24 * time.Hour).Format("2006-01-02")
	upperTime := end.UTC().Add(24 * time.Hour)
	upper := upperTime.Format("2006-01-02") + "z"
	if upperTime.Year() > 9999 {
		upper = ":" // sorts after every four-digit RFC3339 year
	}
	args := []any{authIndices, lower, upper}
	const scope = "auth_index IN ? AND timestamp >= ? AND timestamp < ?"
	return tx.Table("usage_events").Where(scope, args...),
		tx.Table("usage_events_archive").Where(scope, args...).
			Where("NOT EXISTS (SELECT 1 FROM usage_events hot WHERE hot.id = usage_events_archive.id)")
}

func streamBillingRows(tx, query *gorm.DB, start, end time.Time, visit func(entities.UsageEvent) error) error {
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := databaseContext(tx).Err(); err != nil {
			return err
		}
		var event entities.UsageEvent
		if err := tx.ScanRows(rows, &event); err != nil {
			return fmt.Errorf("read billing usage event: %w", err)
		}
		if event.Timestamp.Before(start) || !event.Timestamp.Before(end) {
			continue
		}
		if err := visit(event); err != nil {
			return err
		}
	}
	return rows.Err()
}
