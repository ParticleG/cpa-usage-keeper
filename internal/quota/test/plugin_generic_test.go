package test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cpa-usage-keeper/internal/cpa"
	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
	"cpa-usage-keeper/internal/entities"
	. "cpa-usage-keeper/internal/quota"
)

func genericQuotaService(t *testing.T, mapping string, serve http.HandlerFunc, identities ...entities.UsageIdentity) *Service {
	t.Helper()
	bindings, err := pluginquota.ParseBindings(mapping)
	if err != nil {
		t.Fatal(err)
	}
	db := openQuotaTestDatabase(t)
	for _, identity := range identities {
		seedUsageIdentity(t, db, identity)
	}
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	s := NewServiceWithOptions(db, cpa.NewClient(srv.URL, "test", time.Second, false), ServiceOptions{
		QuotaPluginProviders: bindings, QuotaUpstreamResponsesEnabled: true,
	})
	s.SetRefreshContext(t.Context())
	s.ReconcilePluginQuotas(identities)
	t.Cleanup(s.StopRefreshTasks)
	setRefreshCooldown(s, func(time.Duration) {})
	return s
}

func TestGenericPluginRefreshAndCapabilityLoss(t *testing.T) {
	identity := entities.UsageIdentity{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "gateway", Type: "omp-gateway",
		QuotaPluginID: new("omp-gateway-usage"), SubscriptionPlan: new("pro-20x"), SubscriptionTierName: new("old tier")}
	s := genericQuotaService(t, "omp-gateway:omp-gateway-usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v8/management/plugins/omp-gateway-usage/quota" || r.Method != http.MethodPost {
			t.Errorf("unexpected endpoint: %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"subscription":{"plan":"private-sentinel"},"groups":[
			{"displayName":"Claude","buckets":[
				{"description":"Claude 5 Hour","window":"5h","remainingFraction":0.78,"resetTime":"2026-12-22T13:30:00+08:00"},
				{"description":"Claude 7 Day","window":"Weekly","remainingFraction":0.53},
				{"description":"Claude 7 Day (Fable)","window":"Weekly","remainingFraction":0}]},
			{"displayName":"Claude","buckets":[{"window":"Weekly","remainingFraction":1}]}]}`)
	}, identity)
	if _, err := s.StartInspection(t.Context()); err != nil {
		t.Fatal(err)
	}
	task := waitForRefreshTask(t, s, identity.Identity, RefreshTaskStatusCompleted)
	if task.Quota == nil || task.Quota.Subscription != nil || len(task.Quota.Quota) != 4 {
		t.Fatalf("unexpected windows: %+v", task.Quota)
	}
	rows := task.Quota.Quota
	if rows[0].ResetAt != "2026-12-22T05:30:00Z" || rows[0].GroupLabel != "Claude" || rows[1].Key == rows[2].Key || rows[2].GroupKey == rows[3].GroupKey {
		t.Fatalf("lost window or group identity: %+v", rows)
	}
	for i, want := range []float64{.78, .53, 0, 1} {
		if rows[i].Scope != "plugin_window" || rows[i].RemainingFraction == nil || *rows[i].RemainingFraction != want || rows[i].UsedPercent != nil {
			t.Fatalf("incorrect remaining quota: %+v", rows[i])
		}
	}
	status, err := s.GetInspectionStatus(t.Context())
	if err != nil || status.Unknown != 1 || status.LimitReached != 0 || status.Normal != 0 {
		t.Fatalf("model quota must not classify account: %+v, %v", status, err)
	}
	cache, err := s.GetCachedQuota(t.Context(), CacheRequest{AuthIndexes: []string{identity.Identity}})
	if err != nil || len(cache.Items) != 1 || cache.Items[0].Quota == nil || cache.Items[0].Quota.Subscription != nil ||
		len(cache.Items[0].Quota.Quota) != 4 || cache.Items[0].Quota.Quota[2].Label != "Claude 7 Day (Fable)" {
		t.Fatalf("unexpected cached plugin quota: %+v, %v", cache, err)
	}
	assertGenericDiagnostics(t, task, cache, http.StatusOK)
	identity.QuotaPluginID = new("different-plugin")
	s.ReconcilePluginQuotas([]entities.UsageIdentity{identity})
	if _, err := s.GetRefreshTaskByAuthIndex(t.Context(), identity.Identity); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("stale plugin result: %v", err)
	}
	// Even a reader holding the old matching database row cannot revive the capability.
	if _, err := s.Check(t.Context(), CheckRequest{AuthIndex: identity.Identity}); !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("stale binding was still authorized: %v", err)
	}
}

func TestGenericPluginReplacesBuiltinTasks(t *testing.T) {
	for _, state := range []RefreshTaskStatus{RefreshTaskStatusQueued, RefreshTaskStatusFailed, RefreshTaskStatusCompleted} {
		t.Run(string(state), func(t *testing.T) {
			ctx := t.Context()
			db := openQuotaTestDatabase(t)
			const index = "shared"
			seedUsageIdentity(t, db, entities.UsageIdentity{Identity: index, Type: "codex", AuthType: entities.UsageIdentityAuthTypeCredential})
			bindings, err := pluginquota.ParseBindings("external:external-quota")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v8/management/plugins/external-quota/quota" {
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
				}
				calls.Add(1)
				fmt.Fprint(w, `{"groups":[{"buckets":[{"window":"weekly","remainingFraction":0.5}]}]}`)
			}))
			t.Cleanup(srv.Close)
			s := NewServiceWithOptions(db, cpa.NewClient(srv.URL, "test", time.Second, false), ServiceOptions{
				QuotaPluginProviders: bindings, RefreshWorkerLimit: 1,
			})
			s.SetRefreshContext(ctx)
			t.Cleanup(s.StopRefreshTasks)
			setRefreshCooldown(s, func(time.Duration) {})

			release := sync.OnceFunc(occupyRefreshWorkerToken(s))
			t.Cleanup(release)
			switch state {
			case RefreshTaskStatusQueued:
				if result := queueManualQuotaRefresh(t, s, index); result.Accepted != 1 {
					t.Fatalf("built-in refresh not queued: %+v", result)
				}
			case RefreshTaskStatusFailed:
				setRefreshTask(s, index, &RefreshTaskRecord{AuthIndex: index, Type: "codex", Status: state,
					HTTPStatusCode: new(http.StatusUnauthorized), ExpiresAt: time.Now().Add(RefreshErrorCacheTTL)})
			case RefreshTaskStatusCompleted:
				setRefreshTask(s, index, &RefreshTaskRecord{AuthIndex: index, Type: "codex", Status: state,
					Quota: &CheckResponse{ID: index, Quota: []QuotaRow{{Key: "old"}}}})
			}

			next := entities.UsageIdentity{Identity: index, Type: "external", AuthType: entities.UsageIdentityAuthTypeCredential, QuotaPluginID: new("external-quota")}
			if err := db.Model(&entities.UsageIdentity{}).Where("identity = ?", index).Updates(next).Error; err != nil {
				t.Fatal(err)
			}
			s.ReconcilePluginQuotas([]entities.UsageIdentity{next})
			release()
			s.WaitRefreshTasks()
			if _, err := s.GetRefreshTaskByAuthIndex(ctx, index); !errors.Is(err, ErrTaskNotFound) || calls.Load() != 0 {
				t.Fatalf("built-in task survived provider change: err=%v calls=%d", err, calls.Load())
			}
			status, err := s.GetInspectionStatus(ctx)
			if err != nil || status.Unknown != 1 || status.OtherFailed != 0 {
				t.Fatalf("old task affected inspection: %+v, %v", status, err)
			}
			if err := s.RunAutoRefresh(ctx); err != nil {
				t.Fatal(err)
			}
			waitForRefreshTask(t, s, index, RefreshTaskStatusCompleted)
			cache, err := s.GetCachedQuota(ctx, CacheRequest{AuthIndexes: []string{index}})
			if err != nil || calls.Load() != 1 || len(cache.Items) != 1 || cache.Items[0].Quota == nil ||
				len(cache.Items[0].Quota.Quota) != 1 || cache.Items[0].Quota.Quota[0].Label != "weekly" {
				t.Fatalf("scheduled refresh did not replace old quota: %+v, %v", cache, err)
			}
			next.QuotaPluginID = nil
			s.ReconcilePluginQuotas([]entities.UsageIdentity{next})
			cache, err = s.GetCachedQuota(ctx, CacheRequest{AuthIndexes: []string{index}})
			if err != nil || len(cache.Items) != 0 {
				t.Fatalf("revoked quota remained cached: %+v, %v", cache, err)
			}
		})
	}
}

func TestGenericPluginAutomaticRefreshSkipsUnknownReadings(t *testing.T) {
	identity := entities.UsageIdentity{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "go", Type: "external", QuotaPluginID: new("go-quota")}
	s := genericQuotaService(t, "external:go-quota", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"groups":[{"buckets":[{"window":"rolling","remainingFraction":0.2,"resetTime":"bad"},
			{"window":"weekly","remainingFraction":0},{"window":"monthly","remainingFraction":1},
			{"window":"missing"},{"window":"null","remainingFraction":null},{"window":"invalid","remainingFraction":-1},
			{"window":"invalid","remainingFraction":1.5}]}]}`)
	}, identity)
	if err := s.RunAutoRefresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	task := waitForRefreshTask(t, s, identity.Identity, RefreshTaskStatusCompleted)
	rows := task.Quota.Quota
	if len(rows) != 3 || rows[0].Label != "rolling" || rows[0].ResetAt != "" || rows[0].Window != nil || rows[1].Label != "weekly" || rows[2].Label != "monthly" {
		t.Fatalf("unexpected quota readings: %+v", rows)
	}
}

func TestGenericPluginManagementErrorDoesNotExposeBody(t *testing.T) {
	identity := entities.UsageIdentity{AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "a", Type: "external", QuotaPluginID: new("test-quota")}
	s := genericQuotaService(t, "external:test-quota", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-sentinel", http.StatusUnauthorized)
	}, identity)
	result, err := s.Refresh(t.Context(), RefreshRequest{AuthIndexes: []string{"a"}, Source: RefreshSourceManual})
	if err != nil || result.Accepted != 1 {
		t.Fatalf("manual refresh: %+v, %v", result, err)
	}
	task := waitForRefreshTask(t, s, "a", RefreshTaskStatusFailed)
	cache, err := s.GetCachedQuota(t.Context(), CacheRequest{AuthIndexes: []string{"a"}})
	if err != nil || len(cache.Items) != 1 || cache.Items[0].Status != RefreshTaskStatusFailed {
		t.Fatalf("cached error: %+v, %v", cache, err)
	}
	assertGenericDiagnostics(t, task, cache, http.StatusUnauthorized)
	status, err := s.GetInspectionStatus(t.Context())
	if err != nil || status.OtherFailed != 1 || status.Unauthorized401402 != 0 {
		t.Fatalf("management error misclassified: %+v, %v", status, err)
	}
}

func assertGenericDiagnostics(t *testing.T, task RefreshTaskResponse, cache CacheResponse, code int) {
	t.Helper()
	for _, records := range [][]UpstreamResponse{task.UpstreamResponses, cache.Items[0].UpstreamResponses} {
		if len(records) != 1 || records[0].StatusCode != code || records[0].Body != "" || !strings.HasPrefix(records[0].URL, "/v8/management/plugins/") {
			t.Fatalf("unsafe or missing diagnostics: %+v", records)
		}
	}
	b, err := json.Marshal([]any{task, cache})
	if err != nil || strings.Contains(string(b), "private-sentinel") {
		t.Fatalf("sensitive response escaped into task or cache: %v", err)
	}
}

func TestGenericPluginRejectsUnboundCredentials(t *testing.T) {
	for _, tt := range []struct {
		name, mapping, kind, provider, plugin string
		disabled                              bool
	}{
		{"no configuration", "", "external", "external", "test-quota", false},
		{"wrong plugin", "external:test-quota", "external", "claude", "untrusted", false},
		{"provider alias", "external:test-quota", "other", "external", "test-quota", false},
		{"disabled", "external:test-quota", "external", "external", "test-quota", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id := entities.UsageIdentity{Identity: "x", Type: tt.kind, Provider: tt.provider, AuthType: entities.UsageIdentityAuthTypeCredential, QuotaPluginID: &tt.plugin, Disabled: &tt.disabled}
			s := genericQuotaService(t, tt.mapping, func(w http.ResponseWriter, r *http.Request) { t.Error("unbound request") }, id)
			if _, err := s.Check(t.Context(), CheckRequest{AuthIndex: "x"}); !errors.Is(err, ErrUnsupportedType) {
				t.Fatalf("unbound credential: %v", err)
			}
		})
	}
}
