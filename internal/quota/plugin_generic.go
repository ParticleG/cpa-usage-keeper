package quota

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
	"cpa-usage-keeper/internal/entities"
)

type genericPluginClient interface {
	FetchGenericPluginQuota(context.Context, pluginquota.Binding, string) (*pluginquota.Response, error)
}

type genericPluginProvider struct {
	client  genericPluginClient
	binding pluginquota.Binding
}

func matchesGenericPlugin(identity entities.UsageIdentity, binding pluginquota.Binding) bool {
	return identity.AuthType == entities.UsageIdentityAuthTypeCredential && !identity.IsDeleted &&
		(identity.Disabled == nil || !*identity.Disabled) && strings.TrimSpace(identity.Identity) != "" &&
		identity.QuotaPluginID != nil && *identity.QuotaPluginID == binding.ID()
}

// Generic windows are display-only. They do not imply a plan, account-level
// availability, reset privileges, or a time range for attributing usage costs.
type genericPluginGroups []pluginquota.Group

func (p genericPluginProvider) Check(ctx context.Context, input ProviderInput) (ProviderOutput, error) {
	response, err := p.client.FetchGenericPluginQuota(ctx, p.binding, input.Identity.Identity)
	if err != nil {
		if response != nil && response.StatusCode >= 400 {
			return ProviderOutput{}, ProviderHTTPError{StatusCode: response.StatusCode, Message: pluginQuotaErrorMessage(response)}
		}
		return ProviderOutput{}, err
	}
	return ProviderOutput{Provider: normalizeIdentityType(input.Identity.Type), Result: genericPluginGroups(response.Groups)}, nil
}

func genericPluginRows(groups genericPluginGroups) []QuotaRow {
	rows := make([]QuotaRow, 0)
	for i, group := range groups {
		// Neither window names nor group labels are unique (e.g. model-specific weekly limits).
		key := fmt.Sprintf("plugin:%d", i)
		groupLabel := strings.TrimSpace(group.DisplayName)
		for j, bucket := range group.Buckets {
			remaining := bucket.RemainingFraction
			if remaining == nil || math.IsNaN(*remaining) || *remaining < 0 || *remaining > 1 {
				continue
			}
			label := firstNonEmpty(strings.TrimSpace(bucket.Description), strings.TrimSpace(bucket.Window))
			if label == "" {
				continue
			}
			row := QuotaRow{Key: fmt.Sprintf("%s:%d", key, j), Scope: "plugin_window", Label: label,
				GroupKey: key, GroupLabel: groupLabel, RemainingFraction: remaining}
			if bucket.ResetTime != "" {
				if reset, err := time.Parse(time.RFC3339, bucket.ResetTime); err == nil {
					row.ResetAt = reset.UTC().Format(time.RFC3339Nano)
				}
			}
			rows = append(rows, row)
		}
	}
	return rows
}
