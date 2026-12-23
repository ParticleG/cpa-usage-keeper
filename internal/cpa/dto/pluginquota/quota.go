package pluginquota

import (
	"fmt"
	"strings"
)

// Binding identifies a configured generic quota plugin.
type Binding struct {
	id string
}

// ID returns the validated plugin ID.
func (b Binding) ID() string { return b.id }

// Bindings is an immutable set of configured generic quota plugins.
type Bindings struct {
	byProvider map[string]Binding
}

// ParseBindings parses comma-separated provider:plugin-ID pairs.
func ParseBindings(raw string) (Bindings, error) {
	if strings.TrimSpace(raw) == "" {
		return Bindings{}, nil
	}
	entries := strings.Split(raw, ",")
	bindings := Bindings{byProvider: make(map[string]Binding, len(entries))}
	for _, entry := range entries {
		provider, id, ok := strings.Cut(entry, ":")
		provider = strings.ToLower(strings.TrimSpace(provider))
		id = strings.TrimSpace(id)
		if !ok || !safeSegment(provider) || !safeSegment(id) {
			return Bindings{}, fmt.Errorf("invalid provider or plugin ID")
		}
		if reservedProvider(provider) || reservedPluginID(provider) || reservedPluginID(id) {
			return Bindings{}, fmt.Errorf("reserved provider or plugin ID")
		}
		if _, exists := bindings.byProvider[provider]; exists {
			return Bindings{}, fmt.Errorf("duplicate provider")
		}
		bindings.byProvider[provider] = Binding{id: id}
	}
	return bindings, nil
}

// Lookup returns the configured generic plugin for a provider.
func (b Bindings) Lookup(provider string) (Binding, bool) {
	binding, ok := b.byProvider[strings.ToLower(strings.TrimSpace(provider))]
	return binding, ok
}

func safeSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func reservedProvider(provider string) bool {
	switch provider {
	case "antigravity", "codex", "gemini-cli", "claude", "kimi", "kimi-ai", "kimi.ai", "kimi.com", "meta", "xai", "doubaowork", "qoder", "trae", "workbuddy", "zcode", "opencode-zen-free":
		return true
	default:
		return false
	}
}

func reservedPluginID(id string) bool {
	switch strings.ToLower(id) {
	case "omc-doubaowork-oauth", "omc-qoder-oauth", "omc-trae-oauth", "omc-workbuddy-oauth", "omc-zcode-oauth", "omc-opencode-zen-free":
		return true
	default:
		return false
	}
}

// ID 只接受已接入渠道，不能直接将凭证里的任意插件名拼入管理 API 路径。
func ID(provider string) string {
	switch provider {
	case "doubaowork":
		return "omc-doubaowork-oauth"
	case "qoder":
		return "omc-qoder-oauth"
	case "trae":
		return "omc-trae-oauth"
	case "workbuddy":
		return "omc-workbuddy-oauth"
	case "zcode":
		return "omc-zcode-oauth"
	default:
		return ""
	}
}

// Response 保留 CPA 管理响应供按需排障；不携带请求头或凭证内容。
type Response struct {
	Path         string        `json:"-"`
	StatusCode   int           `json:"-"`
	Body         []byte        `json:"-"`
	Subscription *Subscription `json:"subscription"`
	Groups       []Group       `json:"groups"`
	Summary      []Metric      `json:"summary"`
}

type Subscription struct {
	Plan     string `json:"plan"`
	TierName string `json:"tierName"`
	TierID   string `json:"tierId"`
}

type Group struct {
	DisplayName string   `json:"displayName"`
	Buckets     []Bucket `json:"buckets"`
}

type Bucket struct {
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"resetTime"`
	Description       string   `json:"description"`
}

type Metric struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Value    *float64 `json:"value"`
	Unit     string   `json:"unit"`
	Format   string   `json:"format"`
	Currency string   `json:"currency"`
}
