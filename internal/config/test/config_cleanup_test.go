package test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"cpa-usage-keeper/internal/config"
)

var isolatedConfigEnvKeys = []string{
	"APP_HOST", "APP_PORT", "APP_BASE_PATH", "CPA_PUBLIC_URL", "WORK_DIR", "CPA_BASE_URL", "CPA_MANAGEMENT_KEY",
	"CPA_REQUEST_LOG_ACCESS_ENABLED",
	"REDIS_QUEUE_ADDR", "REDIS_QUEUE_TLS", "REDIS_QUEUE_BATCH_SIZE", "REDIS_QUEUE_IDLE_INTERVAL",
	"BACKUP_ENABLED", "BACKUP_INTERVAL", "BACKUP_RETENTION_DAYS",
	"REQUEST_TIMEOUT", "LOG_LEVEL", "LOG_FILE_ENABLED", "LOG_DIR", "LOG_RETENTION_DAYS",
	"AUTH_ENABLED", "LOGIN_PASSWORD", "AUTH_SESSION_TTL", "TRUSTED_PROXY_CIDRS", "TZ", "TLS_ENABLED", "TLS_CERT_FILE", "TLS_KEY_FILE",
	"TLS_SKIP_VERIFY", "QUOTA_REFRESH_WORKER_LIMIT", "QUOTA_UPSTREAM_RESPONSES_ENABLED", "QUOTA_PLUGIN_PROVIDERS",
	"AUTH_OIDC_ENABLED", "AUTH_OIDC_PROMPT_LOGIN", "AUTH_OIDC_ISSUER", "AUTH_OIDC_CLIENT_ID", "AUTH_OIDC_CLIENT_SECRET", "AUTH_OIDC_REDIRECT_URL", "AUTH_OIDC_ALLOWED_SUBJECTS", "AUTH_OIDC_ALLOWED_USERS",
}

func TestLoadQuotaPluginProviders(t *testing.T) {
	isolateConfigEnv(t)
	setRequiredConfig(t)
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.QuotaPluginProviders.Lookup("other"); ok {
		t.Fatal("generic plugins enabled by default")
	}
	t.Setenv("QUOTA_PLUGIN_PROVIDERS", "other:other-id")
	cfg, err = config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if binding, ok := cfg.QuotaPluginProviders.Lookup("other"); !ok || binding.ID() != "other-id" {
		t.Fatalf("binding = %q, %v", binding.ID(), ok)
	}
	t.Setenv("QUOTA_PLUGIN_PROVIDERS", "codex:other-id")
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("accepted reserved provider")
	}
}

func TestLoadOptionalAccessFlags(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value func(*config.Config) bool
	}{
		{"CPA_REQUEST_LOG_ACCESS_ENABLED", func(cfg *config.Config) bool { return cfg.CPARequestLogAccessEnabled }},
		{"QUOTA_UPSTREAM_RESPONSES_ENABLED", func(cfg *config.Config) bool { return cfg.QuotaUpstreamResponsesEnabled }},
	} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", tc.key, enabled), func(t *testing.T) {
				isolateConfigEnv(t)
				setRequiredConfig(t)
				if enabled {
					t.Setenv(tc.key, "true")
				}
				cfg, err := config.LoadFromEnv()
				if err != nil {
					t.Fatalf("LoadFromEnv: %v", err)
				}
				if got := tc.value(cfg); got != enabled {
					t.Fatalf("flag = %t, want %t", got, enabled)
				}
			})
		}
	}
}

func isolateConfigEnv(t *testing.T) {
	t.Helper()
	previousLocal := time.Local
	t.Cleanup(func() { time.Local = previousLocal })
	for _, key := range isolatedConfigEnvKeys {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
	t.Setenv("LOGIN_PASSWORD", "test-login-password")
}
