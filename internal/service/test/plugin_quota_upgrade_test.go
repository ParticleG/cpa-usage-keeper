package test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"cpa-usage-keeper/internal/cpa"
	"cpa-usage-keeper/internal/cpa/dto/credentials"
	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
	"cpa-usage-keeper/internal/entities"
	"cpa-usage-keeper/internal/quota"
	"cpa-usage-keeper/internal/repository"
	"cpa-usage-keeper/internal/repository/dto"
	"cpa-usage-keeper/internal/service"
)

func TestGenericPluginQuotaCredentialLifecycle(t *testing.T) {
	ctx := t.Context()
	db := openMetadataTestDatabase(t, "plugin-lifecycle.db")
	bindings, err := pluginquota.ParseBindings("external:external-quota")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"groups":[{"buckets":[{"window":"weekly","remainingFraction":0.75}]}]}`)
	}))
	t.Cleanup(srv.Close)
	quotas := quota.NewServiceWithOptions(db, cpa.NewClient(srv.URL, "test", time.Second, false), quota.ServiceOptions{QuotaPluginProviders: bindings})
	quotas.SetRefreshContext(ctx)
	t.Cleanup(quotas.StopRefreshTasks)
	coordinator := &service.CredentialMetadataCoordinator{}
	fetcher := newMetadataTestFetcher()
	syncer := service.NewSyncServiceWithOptions(db, service.SyncServiceOptions{
		BaseURL: srv.URL, MetadataFetcher: fetcher, CredentialMetadata: coordinator, OnCredentialsSynced: quotas.ReconcilePluginQuotas,
	})
	status := service.NewCredentialStatusService(db, &credentialStatusClientStub{}, nil, &service.CredentialMutationLocks{}, coordinator)
	file := credentials.Credential{AuthIndex: "shared", Name: "same.json", Type: "codex", IDToken: &credentials.CredentialIDToken{AccountID: new("old-account")}}
	load := func() entities.UsageIdentity {
		t.Helper()
		row, err := repository.GetActiveCredentialUsageIdentityByAuthIndex(ctx, db, file.AuthIndex)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	syncFile := func() {
		t.Helper()
		fetcher.setCredentials([]credentials.Credential{file})
		if err := syncer.SyncMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	syncFile()
	original := load()
	plan := dto.SubscriptionInfo{Provider: "codex", Plan: "pro-20x", TierID: "old-id", TierName: "old tier"}
	if err := repository.UpdateUsageIdentitySubscription(ctx, db, original, plan, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	file.Type = " CODEX "
	syncFile()
	if saved := load(); saved.SubscriptionPlan == nil || *saved.SubscriptionPlan != plan.Plan {
		t.Fatal("changing provider casing cleared the subscription")
	}

	file.Type, file.IDToken, file.SupportsQuota, file.QuotaPluginID = "external", nil, new(true), "external-quota"
	syncFile()
	if row := load(); row.ID != original.ID || row.SubscriptionPlan != nil || row.SubscriptionTierID != nil || row.SubscriptionTierName != nil {
		t.Fatalf("same-index provider switch retained the old plan: %+v", row)
	}
	request := quota.RefreshRequest{AuthIndexes: []string{file.AuthIndex}, Source: quota.RefreshSourceManual}
	refresh := func() {
		t.Helper()
		result, err := quotas.Refresh(ctx, request)
		if err != nil || result.Accepted != 1 {
			t.Fatalf("refresh rejected: %+v, %v", result, err)
		}
		quotas.WaitRefreshTasks()
		task, err := quotas.GetRefreshTaskByAuthIndex(ctx, file.AuthIndex)
		if err != nil || task.Quota == nil || task.Quota.Subscription != nil || len(task.Quota.Quota) != 1 {
			t.Fatalf("unexpected task after provider switch: %+v, %v", task, err)
		}
		cache, err := quotas.GetCachedQuota(ctx, quota.CacheRequest{AuthIndexes: request.AuthIndexes})
		if err != nil || len(cache.Items) != 1 || cache.Items[0].Quota == nil || cache.Items[0].Quota.Subscription != nil {
			t.Fatalf("unexpected plugin cache: %+v, %v", cache, err)
		}
	}
	refresh()
	if _, err := status.SetCredentialDisabled(ctx, file.AuthIndex, true); err != nil {
		t.Fatal(err)
	}
	file.Disabled = new(true)
	syncFile()
	if _, err := quotas.GetRefreshTaskByAuthIndex(ctx, file.AuthIndex); !errors.Is(err, quota.ErrTaskNotFound) {
		t.Fatalf("disabled credential retained a cache entry: %v", err)
	}
	if result, err := quotas.Refresh(ctx, request); err != nil || result.Skipped != 1 || result.Accepted != 0 {
		t.Fatalf("disabled credential accepted: %+v, %v", result, err)
	}
	if _, err := status.SetCredentialDisabled(ctx, file.AuthIndex, false); err != nil {
		t.Fatal(err)
	}
	// The page reloads before the debounced metadata fetch. The local enable must suffice.
	if supported := quotas.PluginQuotaSupported(load()); supported == nil || !*supported {
		t.Fatal("quota action hidden immediately after re-enabling")
	}
	refresh()
	if calls.Load() != 2 {
		t.Fatalf("unexpected number of plugin requests: %d", calls.Load())
	}
}

func TestGenericPluginQuotaUsesFirstSyncedAuthIndex(t *testing.T) {
	ctx := t.Context()
	db := openMetadataTestDatabase(t, "duplicate-plugin.db")
	bindings, err := pluginquota.ParseBindings("external:first-quota,other:second-quota")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v8/management/plugins/first-quota/quota" {
			t.Errorf("duplicate selected the wrong plugin: %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"groups":[{"buckets":[{"window":"weekly","remainingFraction":0.75}]}]}`)
	}))
	t.Cleanup(srv.Close)
	quotas := quota.NewServiceWithOptions(db, cpa.NewClient(srv.URL, "test", time.Second, false), quota.ServiceOptions{QuotaPluginProviders: bindings})
	t.Cleanup(quotas.StopRefreshTasks)
	fetcher := newMetadataTestFetcher()
	syncer := service.NewSyncServiceWithOptions(db, service.SyncServiceOptions{
		BaseURL: srv.URL, MetadataFetcher: fetcher, OnCredentialsSynced: quotas.ReconcilePluginQuotas,
	})
	first := credentials.Credential{AuthIndex: " shared ", Name: "first.json", Type: "external", QuotaPluginID: "first-quota", SupportsQuota: new(true)}
	second := credentials.Credential{AuthIndex: "shared", Name: "second.json", Type: "other", QuotaPluginID: "second-quota", SupportsQuota: new(true)}
	syncFiles := func() {
		t.Helper()
		fetcher.setCredentials([]credentials.Credential{first, second})
		if err := syncer.SyncMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	syncFiles()
	request := quota.CheckRequest{AuthIndex: "shared"}
	result, err := quotas.Check(ctx, request)
	if err != nil || len(result.Quota) != 1 || result.Quota[0].Label != "weekly" {
		t.Fatalf("first credential was not refreshable: %+v, %v", result, err)
	}
	original, err := repository.GetActiveCredentialUsageIdentityByAuthIndex(ctx, db, request.AuthIndex)
	if err != nil {
		t.Fatal(err)
	}
	first.SupportsQuota = new(false)
	second.Type, second.QuotaPluginID = first.Type, first.QuotaPluginID
	syncFiles()
	if supported := quotas.PluginQuotaSupported(original); supported == nil || *supported {
		t.Fatal("later duplicate restored the revoked capability for a stale reader")
	}
	if _, err := quotas.Check(ctx, request); !errors.Is(err, quota.ErrUnsupportedType) {
		t.Fatalf("unsupported first credential overridden by duplicate: %v", err)
	}
}

func TestGenericPluginQuotaUpgradeRequiresSuccessfulCredentialSync(t *testing.T) {
	ctx := t.Context()
	db := openMetadataTestDatabase(t, "legacy-plugin.db")
	const plugin = "omp-gateway-usage"
	legacy := entities.UsageIdentity{
		AuthType: entities.UsageIdentityAuthTypeCredential, Identity: "gateway", Type: "omp-gateway",
		Name: "gateway.json", QuotaPluginID: new(plugin),
	}
	if err := repository.ReplaceUsageIdentitiesForAuthType(ctx, db, []entities.UsageIdentity{legacy}, legacy.AuthType, time.Now()); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"groups":[{"buckets":[{"window":"5h","remainingFraction":0.75}]}]}`)
	}))
	t.Cleanup(srv.Close)
	bindings, err := pluginquota.ParseBindings("omp-gateway:" + plugin)
	if err != nil {
		t.Fatal(err)
	}
	quotas := quota.NewServiceWithOptions(db, cpa.NewClient(srv.URL, "test", time.Second, false), quota.ServiceOptions{QuotaPluginProviders: bindings})
	quotas.SetRefreshContext(ctx)
	t.Cleanup(quotas.StopRefreshTasks)
	fetcher := newMetadataTestFetcher()
	syncer := service.NewSyncServiceWithOptions(db, service.SyncServiceOptions{
		BaseURL: srv.URL, MetadataFetcher: fetcher, OnCredentialsSynced: quotas.ReconcilePluginQuotas,
	})
	request := quota.RefreshRequest{AuthIndexes: []string{legacy.Identity}, Source: quota.RefreshSourceManual}
	assertSkipped := func() {
		t.Helper()
		result, err := quotas.Refresh(ctx, request)
		if err != nil || result.Accepted != 0 || result.Skipped != 1 || len(result.Rejected) != 0 {
			t.Fatalf("expected unsupported credential, got %+v, %v", result, err)
		}
		if _, err := quotas.Check(ctx, quota.CheckRequest{AuthIndex: legacy.Identity}); !errors.Is(err, quota.ErrUnsupportedType) {
			t.Fatalf("direct check trusted stale capability: %v", err)
		}
	}
	assertSkipped()
	fetcher.credentialsErr = errors.New("credentials unavailable")
	if err := syncer.SyncMetadata(ctx); err == nil {
		t.Fatal("expected failed credential sync")
	}
	assertSkipped()
	file := credentials.Credential{AuthIndex: legacy.Identity, Name: legacy.Name, Type: legacy.Type, QuotaPluginID: plugin}
	syncFile := func() {
		t.Helper()
		fetcher.setCredentials([]credentials.Credential{file})
		if err := syncer.SyncMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	syncFile()
	assertSkipped()
	if calls.Load() != 0 {
		t.Fatal("quota request reached CPA without explicit capability")
	}
	file.SupportsQuota = new(true)
	syncFile()
	result, err := quotas.Refresh(ctx, request)
	if err != nil || result.Accepted != 1 || result.Skipped != 0 {
		t.Fatalf("matching explicit capability did not enable refresh: %+v, %v", result, err)
	}
}
