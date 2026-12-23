package quota

import (
	"testing"

	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
)

func TestPluginBindingsCannotShadowDefaultProviders(t *testing.T) {
	registry := NewDefaultProviderRegistry(nil, DefaultProviderConfigs())
	for provider := range registry.handlers {
		if _, err := pluginquota.ParseBindings(provider + ":external-quota"); err == nil {
			t.Errorf("generic quota binding can override registered provider %q", provider)
		}
	}
}
