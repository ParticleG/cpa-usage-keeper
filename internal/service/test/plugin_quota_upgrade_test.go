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
	"cpa-usage-keeper/internal/service"
)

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
