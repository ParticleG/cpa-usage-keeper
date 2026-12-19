package test

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"cpa-usage-keeper/internal/entities"
	"cpa-usage-keeper/internal/repository"
	repositorydto "cpa-usage-keeper/internal/repository/dto"
	"cpa-usage-keeper/internal/service"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestProcessRedisUsageInboxBatchesProcessedMarks(t *testing.T) {
	db := openUsageServiceTestDatabase(t)
	const rowCount = 301
	now := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	rows, err := repository.InsertRedisUsageInboxMessages(db, redisInboxBatchInputs("batch-mark", rowCount, now))
	if err != nil {
		t.Fatalf("seed redis usage inbox rows: %v", err)
	}

	var queries strings.Builder
	loggedDB := db.Session(&gorm.Session{Logger: gormlogger.New(log.New(&queries, "", 0), gormlogger.Config{LogLevel: gormlogger.Info})})
	notifier := &recordingUsageAggregationNotifier{}
	live := service.NewUsageEventsNotifier()
	wake, unsubscribe := live.Subscribe()
	defer unsubscribe()
	syncService := service.NewSyncServiceWithOptions(loggedDB, service.SyncServiceOptions{PricingCatalog: emptyPricingCatalogForTest(),
		UsageEventsLive:          live,
		BaseURL:                  "https://cpa.example.com",
		Now:                      func() time.Time { return now },
		UsageAggregationNotifier: notifier,
	})
	result, err := syncService.ProcessRedisUsageInbox(context.Background())
	if err != nil {
		t.Fatalf("ProcessRedisUsageInbox returned error: %v", err)
	}
	if result == nil || result.InsertedEvents != rowCount {
		t.Fatalf("expected %d inserted events, got %+v", rowCount, result)
	}
	select {
	case <-wake:
	default:
		t.Fatal("committed batch did not wake live subscriber")
	}
	if updates := strings.Count(queries.String(), "UPDATE `redis_usage_inboxes`"); updates != 2 {
		t.Fatalf("expected 2 batched inbox UPDATE statements, got %d", updates)
	}
	var storedInbox []entities.RedisUsageInbox
	if err := db.Order("id ASC").Find(&storedInbox).Error; err != nil {
		t.Fatalf("load processed inbox rows: %v", err)
	}
	var storedEvents []entities.UsageEvent
	if err := db.Order("id ASC").Find(&storedEvents).Error; err != nil {
		t.Fatalf("load inserted usage events: %v", err)
	}
	if len(storedInbox) != rowCount || len(storedEvents) != rowCount {
		t.Fatalf("expected %d inbox rows and events, got inbox=%d events=%d", rowCount, len(storedInbox), len(storedEvents))
	}
	eventKeyByRequestID := make(map[string]string, len(storedEvents))
	for _, event := range storedEvents {
		eventKeyByRequestID[event.RequestID] = event.EventKey
	}
	for i, inbox := range storedInbox {
		expectedRequestID := fmt.Sprintf("batch-mark-%d", i)
		expectedEventKey, exists := eventKeyByRequestID[expectedRequestID]
		if !exists || expectedEventKey == "" {
			t.Fatalf("missing persisted event mapping for request_id %q", expectedRequestID)
		}
		if inbox.ID != rows[i].ID || inbox.Status != repository.RedisUsageInboxStatusProcessed || inbox.UsageEventKey != expectedEventKey {
			t.Fatalf("unexpected inbox/event mapping at index %d: inbox=%+v expected_event_key=%q", i, inbox, expectedEventKey)
		}
	}
}

func TestProcessRedisUsageInboxRollsBackAllChunksWhenLaterProcessedMarkFails(t *testing.T) {
	db := openUsageServiceTestDatabase(t)
	const rowCount = 301
	now := time.Date(2026, 7, 23, 10, 30, 0, 0, time.UTC)
	rows, err := repository.InsertRedisUsageInboxMessages(db, redisInboxBatchInputs("batch-rollback", rowCount, now))
	if err != nil {
		t.Fatalf("seed redis usage inbox rows: %v", err)
	}
	if err := db.Exec(fmt.Sprintf(
		`CREATE TRIGGER fail_later_processed_mark BEFORE UPDATE OF status ON redis_usage_inboxes WHEN OLD.id = %d AND NEW.status = 'processed' BEGIN SELECT RAISE(ABORT, 'later processed mark failed'); END;`,
		rows[300].ID,
	)).Error; err != nil {
		t.Fatalf("create later-batch failure trigger: %v", err)
	}

	notifier := &recordingUsageAggregationNotifier{}
	live := service.NewUsageEventsNotifier()
	wake, unsubscribe := live.Subscribe()
	defer unsubscribe()
	syncService := service.NewSyncServiceWithOptions(db, service.SyncServiceOptions{PricingCatalog: emptyPricingCatalogForTest(),
		UsageEventsLive:          live,
		BaseURL:                  "https://cpa.example.com",
		Now:                      func() time.Time { return now },
		UsageAggregationNotifier: notifier,
	})
	result, err := syncService.ProcessRedisUsageInbox(context.Background())
	if err == nil || !strings.Contains(err.Error(), "later processed mark failed") {
		t.Fatalf("expected later processed mark failure, got result=%+v err=%v", result, err)
	}
	if notifier.usageCalls != 0 {
		t.Fatalf("expected no commit notification after rollback, got %d", notifier.usageCalls)
	}
	select {
	case <-wake:
		t.Fatal("rollback woke live subscriber")
	default:
	}
	var eventCount int64
	if err := db.Model(&entities.UsageEvent{}).Count(&eventCount).Error; err != nil {
		t.Fatalf("count rolled-back usage events: %v", err)
	}
	if eventCount != 0 {
		t.Fatalf("expected all usage events rolled back, got %d", eventCount)
	}
	var stored []entities.RedisUsageInbox
	if err := db.Order("id ASC").Find(&stored).Error; err != nil {
		t.Fatalf("load failed inbox rows: %v", err)
	}
	if len(stored) != rowCount {
		t.Fatalf("expected %d inbox rows, got %d", rowCount, len(stored))
	}
	for i, row := range stored {
		if row.Status != repository.RedisUsageInboxStatusProcessFailed || row.AttemptCount != 1 {
			t.Fatalf("expected process_failed retry state at index %d, got %+v", i, row)
		}
		if row.UsageEventKey != "" || row.ProcessedAt != nil {
			t.Fatalf("expected processed fields rolled back at index %d, got %+v", i, row)
		}
	}
}

func TestProcessRedisUsageInboxDiscardsOnlyRejectedData(t *testing.T) {
	db := openUsageServiceTestDatabase(t)
	if _, err := repository.InsertRedisUsageInboxMessages(db, redisInboxBatchInputs("constraint", 3, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER reject_one BEFORE INSERT ON usage_events WHEN NEW.request_id = 'constraint-1' BEGIN SELECT RAISE(ABORT, 'invalid data'); END`).Error; err != nil {
		t.Fatal(err)
	}
	syncer := service.NewSyncServiceWithOptions(db, service.SyncServiceOptions{PricingCatalog: emptyPricingCatalogForTest(), UsageAggregationNotifier: &recordingUsageAggregationNotifier{}})
	for attempt := 1; attempt <= 5; attempt++ {
		if _, err := syncer.ProcessRedisUsageInbox(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid data") {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if result, err := syncer.ProcessRedisUsageInbox(t.Context()); err != nil || result.InsertedEvents != 2 {
		t.Fatalf("expected remaining good rows, got result=%+v err=%v", result, err)
	}
	var requests []string
	if err := db.Model(&entities.UsageEvent{}).Order("id").Pluck("request_id", &requests).Error; err != nil || strings.Join(requests, ",") != "constraint-0,constraint-2" {
		t.Fatalf("stored requests=%v err=%v", requests, err)
	}
}

func TestProcessRedisUsageInboxRecoversFromStorageFailure(t *testing.T) {
	for _, fault := range []string{"database or disk is full", "database is locked"} {
		t.Run(fault, func(t *testing.T) {
			db := openUsageServiceTestDatabase(t)
			rows, err := repository.InsertRedisUsageInboxMessages(db, redisInboxBatchInputs("storage", 2, time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			var recoverStorage func()
			if fault == "database or disk is full" {
				// 强制真实 SQLite INSERT 需要新页，不占满宿主机文件系统。
				for _, statement := range []string{
					`CREATE TABLE pressure (payload BLOB)`,
					`CREATE TRIGGER need_page AFTER INSERT ON usage_events BEGIN INSERT INTO pressure VALUES (zeroblob(1048576)); END`,
					`PRAGMA max_page_count = 1`,
				} {
					if err := db.Exec(statement).Error; err != nil {
						t.Fatal(err)
					}
				}
				recoverStorage = func() {
					if err := db.Exec(`PRAGMA max_page_count = 1000000`).Error; err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if err := db.Exec(`PRAGMA busy_timeout = 0`).Error; err != nil {
					t.Fatal(err)
				}
				var file string
				if err := db.Raw(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file).Error; err != nil {
					t.Fatal(err)
				}
				other, err := sql.Open("sqlite3", file)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if _, err := other.Exec(`BEGIN IMMEDIATE`); err != nil {
					t.Fatal(err)
				}
				recoverStorage = func() {
					if _, err := other.Exec(`ROLLBACK`); err != nil {
						t.Fatal(err)
					}
				}
			}

			notifier := &recordingUsageAggregationNotifier{}
			syncer := service.NewSyncServiceWithOptions(db, service.SyncServiceOptions{PricingCatalog: emptyPricingCatalogForTest(), UsageAggregationNotifier: notifier})
			for attempt := 1; attempt <= 6; attempt++ {
				result, err := syncer.ProcessRedisUsageInbox(t.Context())
				if err == nil || !strings.Contains(err.Error(), fault) || result == nil || !result.RetryPending || result.DiscardedRows != 0 {
					t.Fatalf("attempt %d: result=%+v err=%v", attempt, result, err)
				}
			}
			assertTokenProcessorUsageEventCount(t, db, 0)
			for _, original := range rows {
				var stored entities.RedisUsageInbox
				if err := db.First(&stored, original.ID).Error; err != nil || stored.RawMessage != original.RawMessage || stored.Status != repository.RedisUsageInboxStatusPending || stored.AttemptCount != 0 {
					t.Fatalf("inbox changed during outage: row=%+v err=%v", stored, err)
				}
			}
			recoverStorage()
			if result, err := syncer.ProcessRedisUsageInbox(t.Context()); err != nil || result.InsertedEvents != 2 {
				t.Fatalf("recovery: result=%+v err=%v", result, err)
			}
			if result, err := syncer.ProcessRedisUsageInbox(t.Context()); err != nil || !result.Empty || notifier.usageCalls != 1 {
				t.Fatalf("repeated processing: result=%+v notifications=%d err=%v", result, notifier.usageCalls, err)
			}
			assertTokenProcessorUsageEventCount(t, db, 2)
		})
	}
}

func redisInboxBatchInputs(prefix string, rowCount int, poppedAt time.Time) []repositorydto.RedisInboxInsert {
	inputs := make([]repositorydto.RedisInboxInsert, 0, rowCount)
	for i := 0; i < rowCount; i++ {
		inputs = append(inputs, repositorydto.RedisInboxInsert{
			Source: "redis_subscribe:usage",
			RawMessage: fmt.Sprintf(
				`{"timestamp":"2026-07-23T09:59:00Z","provider":"OpenAI","auth_type":"api_key","auth_index":"batch-auth","model":"gpt-5.6","execution_id":"fixture-execution","request_id":"%s-%d","executor_type":"CodexExecutor","tokens":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`,
				prefix,
				i,
			),
			PoppedAt: poppedAt,
		})
	}
	return inputs
}
