package poller_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"cpa-usage-keeper/internal/poller"
	"github.com/sirupsen/logrus"
)

func TestRedisIngestStartupAllFailedBackoffIncreasesFromTenSeconds(t *testing.T) {
	runner := poller.NewRedisIngestRunner(
		fakeSubscribeSource{err: errors.New("subscribe unavailable")},
		&fakePullSource{err: errors.New("redis unavailable")},
		&fakePullSource{err: errors.New("http unavailable")},
		newFakeInboxWriter(),
		poller.RedisIngestRunnerConfig{IdleInterval: time.Millisecond, BatchSize: 10},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var delays []time.Duration
	setRedisIngestRunnerSleep(t, runner, func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		if len(delays) == 3 {
			cancel()
			return false
		}
		return true
	})

	if err := runner.Run(ctx); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	requireDurations(t, delays, []time.Duration{10 * time.Second, 20 * time.Second, 30 * time.Second})
}

func TestRedisIngestRunnerHTTPPullFailureKeepsOneSecondInitialBackoff(t *testing.T) {
	httpSource := &fakePullSource{errs: []error{nil, errors.New("http unavailable")}}
	runner := poller.NewRedisIngestRunner(
		fakeSubscribeSource{err: errors.New("subscribe unavailable")},
		&fakePullSource{err: errors.New("redis unavailable")},
		httpSource,
		newFakeInboxWriter(),
		poller.RedisIngestRunnerConfig{IdleInterval: time.Hour, BatchSize: 10},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var delays []time.Duration
	setRedisIngestRunnerSleep(t, runner, func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		cancel()
		return false
	})

	if err := runner.Run(ctx); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if calls := httpSource.callCount(); calls != 2 {
		t.Fatalf("expected startup HTTP success followed by one failed HTTP retry, got %d calls", calls)
	}
	requireDurations(t, delays, []time.Duration{time.Second})
}

func TestRedisIngestRetriesPoppedBatchBeforeNextPull(t *testing.T) {
	const message = `{"request_id":"popped-once"}`
	source := &fakePullSource{batches: [][]string{{`{"refresh":true}`, message}}}
	writer := newFakeInboxWriter()
	observer := &controlObserverStub{}
	writer.err = errors.New("database or disk is full")
	runner := poller.NewRedisIngestRunner(
		fakeSubscribeSource{err: errors.New("subscribe unavailable")}, source, &fakePullSource{},
		poller.NewControlAwareRedisInboxWriter(writer, observer),
		poller.RedisIngestRunnerConfig{IdleInterval: time.Minute, BatchSize: 10},
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var delays []time.Duration
	setRedisIngestRunnerSleep(t, runner, func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		if len(delays) == 2 {
			if source.callCount() != 1 {
				t.Fatal("popped another batch while storage was unavailable")
			}
			writer.err = nil
		}
		if len(delays) == 3 {
			cancel()
			return false
		}
		return true
	})
	if err := runner.Run(ctx); err != nil {
		t.Fatal(err)
	}
	requireDurations(t, delays, []time.Duration{time.Second, 2 * time.Second, time.Minute})
	if _, _, refresh, _ := observer.counts(); refresh != 1 {
		t.Fatalf("mixed batch replayed control message %d times", refresh)
	}
	insert := writer.waitForInsert(t)
	if insert.source != poller.RedisIngestSourceRedisPull || len(insert.messages) != 1 || insert.messages[0] != message || len(writer.ch) != 0 {
		t.Fatalf("expected original batch committed once, got %+v", insert)
	}
}

func TestRedisIngestRetriesSubscribedBatch(t *testing.T) {
	db := openPollerTestDB(t)
	if err := db.Exec(`PRAGMA query_only = ON`).Error; err != nil {
		t.Fatal(err)
	}
	const message = `{"request_id":"subscription"}`
	sub := &blockingSubscription{messages: make(chan string)}
	runner := poller.NewRedisIngestRunner(
		fakeSubscribeSource{sub: sub}, &fakePullSource{}, &fakePullSource{},
		poller.NewControlAwareRedisInboxWriter(poller.NewRedisInboxWriter(db), nil),
		poller.RedisIngestRunnerConfig{BatchSize: 1},
	)
	var delays []time.Duration
	setRedisIngestRunnerSleep(t, runner, func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		if err := db.Exec(`PRAGMA query_only = OFF`).Error; err != nil {
			t.Error(err)
		}
		return len(delays) == 1
	})
	stop := startRedisIngestTestRunner(t, runner)
	// 第二次 Receive 表示上一条推送已经处理完毕；控制消息本身不入库。
	for _, raw := range []string{message, `{"refresh":true}`} {
		select {
		case sub.messages <- raw:
		case <-time.After(2 * time.Second):
			t.Fatal("subscription did not resume")
		}
	}
	stop()
	requireDurations(t, delays, []time.Duration{time.Second})
	var messages []string
	if err := db.Table("redis_usage_inboxes").Where("source = ?", poller.RedisIngestSourceSubscribe).Pluck("raw_message", &messages).Error; err != nil || len(messages) != 1 || messages[0] != message {
		t.Fatalf("stored messages=%v err=%v", messages, err)
	}
	if status := runner.Status(); status.LastError != "" {
		t.Fatalf("writer error still reported after recovery: %+v", status)
	}
}

func TestRedisIngestRunnerStartupHTTPInboxWriteFailureUsesOneSecondBackoff(t *testing.T) {
	logs := capturePollerLogs(t, logrus.DebugLevel)
	writer := newFakeInboxWriter()
	writer.err = errors.New("sqlite locked")
	runner := poller.NewRedisIngestRunner(
		fakeSubscribeSource{err: errors.New("subscribe unavailable")},
		&fakePullSource{err: errors.New("redis unavailable")},
		&fakePullSource{batches: [][]string{{`{"request_id":"http"}`}}},
		writer,
		poller.RedisIngestRunnerConfig{IdleInterval: time.Millisecond, BatchSize: 10},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var delays []time.Duration
	setRedisIngestRunnerSleep(t, runner, func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		cancel()
		return false
	})
	done := make(chan struct{})
	go func() {
		_ = runner.Run(ctx)
		close(done)
	}()

	attempt := writer.waitForAttempt(t)
	if attempt.source != poller.RedisIngestSourceHTTPPull {
		t.Fatalf("expected failed write attempt from HTTP source, got %q", attempt.source)
	}
	waitForLogContains(t, logs, "redis ingest inbox write retry scheduled", "retry_after=1s")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for runner to stop")
	}
	requireDurations(t, delays, []time.Duration{time.Second})
}
