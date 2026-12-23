package quota

import (
	"errors"
	"testing"
	"time"

	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
	"cpa-usage-keeper/internal/entities"
)

func TestPluginSwitchRejectsLateBuiltinWrites(t *testing.T) {
	bindings, err := pluginquota.ParseBindings("external:external-quota")
	if err != nil {
		t.Fatal(err)
	}
	s := NewServiceWithOptions(nil, nil, ServiceOptions{QuotaPluginProviders: bindings})
	t.Cleanup(s.StopRefreshTasks)
	old := entities.UsageIdentity{Identity: "shared", Type: "codex", AuthType: entities.UsageIdentityAuthTypeCredential}
	next := entities.UsageIdentity{Identity: old.Identity, Type: "external", AuthType: old.AuthType, QuotaPluginID: new("external-quota")}
	generation := s.quotaCacheGeneration()
	task, created := s.ensureRefreshTaskWithIdentity(old.Identity, RefreshSourceManual, old)
	if !created {
		t.Fatal("initial Codex task not queued")
	}
	if _, _, started := s.markRefreshTaskRunning(task); !started {
		t.Fatal("initial Codex task not running")
	}
	s.ReconcilePluginQuotas([]entities.UsageIdentity{next})
	s.markRefreshTaskCompleted(task, CheckResponse{ID: old.Identity}, nil)
	if _, err := s.GetRefreshTaskByAuthIndex(t.Context(), old.Identity); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("late Codex result survived the switch: %v", err)
	}
	if _, created := s.ensureRefreshTaskWithIdentityAtGeneration(old.Identity, RefreshSourceScheduled, old, &generation); created {
		t.Fatal("stale credential scan queued a Codex refresh after the switch")
	}
	if s.mergeUsageHeaderQuotaCache(old.Identity, CheckResponse{ID: old.Identity}, time.Now(), time.Time{}, old, generation) {
		t.Fatal("late Codex header replaced the plugin cache")
	}
}

func TestPluginBindingsCannotShadowDefaultProviders(t *testing.T) {
	registry := NewDefaultProviderRegistry(nil, DefaultProviderConfigs())
	for provider := range registry.handlers {
		if _, err := pluginquota.ParseBindings(provider + ":external-quota"); err == nil {
			t.Errorf("generic quota binding can override registered provider %q", provider)
		}
	}
}
