package test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	. "cpa-usage-keeper/internal/api"
	"cpa-usage-keeper/internal/cpa"
	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
	"cpa-usage-keeper/internal/entities"
	"cpa-usage-keeper/internal/quota"
)

func TestUsageIdentitiesExposeConfiguredPluginAvailability(t *testing.T) {
	bindings, err := pluginquota.ParseBindings("external:trusted-quota")
	if err != nil {
		t.Fatal(err)
	}
	s := quota.NewServiceWithOptions(nil, cpa.NewClient("http://localhost", "test", time.Second, false), quota.ServiceOptions{QuotaPluginProviders: bindings})
	t.Cleanup(s.StopRefreshTasks)
	items := []entities.UsageIdentity{
		{Identity: "matched", Type: "external", AuthType: entities.UsageIdentityAuthTypeCredential, QuotaPluginID: new("trusted-quota"), SubscriptionPlan: new("pro-20x")},
		{Identity: "lost", Type: "external", AuthType: entities.UsageIdentityAuthTypeCredential},
		{Identity: "wrong", Type: "external", AuthType: entities.UsageIdentityAuthTypeCredential, QuotaPluginID: new("other")},
	}
	router := NewRouter(nil, nil, nil, nil, AuthConfig{}, nil, "", OptionalProviders{UsageIdentity: identityMetadataStub{activeItems: items}, Quota: s})
	for _, row := range items {
		if supported := s.PluginQuotaSupported(row); supported == nil || *supported {
			t.Fatalf("plugin available before credential sync: %s", row.Identity)
		}
	}
	s.ReconcilePluginQuotas(items)
	resp := serveAPIGet(router, "/api/v1/usage/identities")
	var body struct {
		Identities []struct {
			Identity     string                  `json:"identity"`
			Supported    *bool                   `json:"plugin_quota_supported"`
			Subscription *quota.SubscriptionInfo `json:"subscription"`
		} `json:"identities"`
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &body) != nil || len(body.Identities) != len(items) {
		t.Fatalf("unexpected credential list: %s", resp.Body)
	}
	for _, row := range body.Identities {
		if row.Subscription != nil {
			t.Fatalf("generic credential inherited an old plan: %+v", row)
		}
		if row.Supported == nil || *row.Supported != (row.Identity == "matched") {
			t.Fatalf("incorrect plugin availability: %+v", row)
		}
	}
}
