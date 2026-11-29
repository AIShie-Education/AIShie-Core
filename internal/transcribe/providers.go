// Package transcribe runs Core's built-in PDF and plain-text transcription
// worker and validates platform transcription configuration. PDF slices are
// produced in pure Go (package pdfcut) and transcribed statelessly through the
// agent runtime service API using Ed25519 service assertions.
package transcribe

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/secrets"
	"github.com/AIShie-Education/AIShie-Core/internal/sso"
)

const (
	DefaultConcurrency     = 2
	MinConcurrency         = 1
	MaxConcurrency         = 8
	MinOutputTokens        = 256
	MaxOutputTokens        = 65536
	DefaultMaxOutputTokens = 8192
	maxModelLen            = 200
	maxBaseURLLen          = 500
	maxRegionLen           = 64
	maxAPIKeyLen           = 4096
)

// ProviderSpec describes one supported model provider and its compatible adapters.
type ProviderSpec struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	DefaultAdapter  string   `json:"default_adapter"`
	Adapters        []string `json:"adapters"`
	DefaultBaseURL  string   `json:"default_base_url,omitempty"`
	SupportsBaseURL bool     `json:"supports_base_url"`
	RequiresRegion  bool     `json:"requires_region"`
}

var catalog = []ProviderSpec{
	{
		ID:              "anthropic",
		Label:           "Anthropic",
		DefaultAdapter:  "anthropic",
		Adapters:        []string{"anthropic"},
		SupportsBaseURL: true,
	},
	{
		ID:              "openai",
		Label:           "OpenAI",
		DefaultAdapter:  "openai_responses",
		Adapters:        []string{"openai_responses", "openai_chat"},
		SupportsBaseURL: true,
	},
	{
		ID:              "gemini",
		Label:           "Google Gemini",
		DefaultAdapter:  "gemini",
		Adapters:        []string{"gemini"},
		SupportsBaseURL: true,
	},
	{
		ID:              "openrouter",
		Label:           "OpenRouter",
		DefaultAdapter:  "openai_chat",
		Adapters:        []string{"openai_chat", "openai_responses", "anthropic"},
		DefaultBaseURL:  "https://openrouter.ai/api/v1",
		SupportsBaseURL: true,
	},
	{
		ID:              "deepseek",
		Label:           "DeepSeek",
		DefaultAdapter:  "openai_chat",
		Adapters:        []string{"openai_chat"},
		DefaultBaseURL:  "https://api.deepseek.com",
		SupportsBaseURL: true,
	},
	{
		ID:              "qwen",
		Label:           "Qwen",
		DefaultAdapter:  "openai_chat",
		Adapters:        []string{"openai_chat"},
		DefaultBaseURL:  "https://dashscope.aliyuncs.com/compatible-mode/v1",
		SupportsBaseURL: true,
	},
	{
		ID:              "glm",
		Label:           "Zhipu GLM",
		DefaultAdapter:  "openai_chat",
		Adapters:        []string{"openai_chat"},
		DefaultBaseURL:  "https://api.z.ai/api/paas/v4",
		SupportsBaseURL: true,
	},
	{
		ID:             "bedrock",
		Label:          "Amazon Bedrock",
		DefaultAdapter: "bedrock_converse",
		Adapters:       []string{"bedrock_converse"},
		RequiresRegion: true,
	},
}

// Providers returns a defensive copy of the static transcription provider catalog.
func Providers() []ProviderSpec {
	out := make([]ProviderSpec, len(catalog))
	for i, p := range catalog {
		out[i] = p
		out[i].Adapters = slices.Clone(p.Adapters)
	}
	return out
}

// FindProvider looks up a provider specification by wire ID.
func FindProvider(id string) (ProviderSpec, bool) {
	for _, p := range catalog {
		if p.ID == id {
			return p, true
		}
	}
	return ProviderSpec{}, false
}

// SecretBinding returns the AEAD binding for the sealed transcription API key.
func SecretBinding() secrets.Binding {
	return secrets.Binding{
		Purpose: "document_transcription_settings.api_key",
		Owner:   "singleton",
	}
}

// ConfigInput holds raw settings supplied by an administrator before validation.
type ConfigInput struct {
	Enabled         bool
	Provider        *string
	Adapter         *string
	Model           *string
	BaseURL         *string
	Region          *string
	MaxOutputTokens *int32
	Temperature     *float64
	ReasoningEffort *string
	Concurrency     int32
}

// ValidatedConfig is the normalized representation stored in PostgreSQL and
// translated into runner Model payloads.
type ValidatedConfig struct {
	Enabled         bool
	Provider        *string
	Adapter         *string
	Model           *string
	BaseURL         *string
	Region          *string
	MaxOutputTokens *int32
	Temperature     *float64
	ReasoningEffort *string
	Concurrency     int32
}

// HostLookup resolves a hostname to IP addresses for SSRF validation.
type HostLookup func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func trimOpt(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.TrimSpace(*s)
	if v == "" {
		return nil
	}
	return &v
}

// ValidateAPIKey trims a plaintext provider API key and checks its bounds without
// repeating its content in any error message.
func ValidateAPIKey(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch {
	case v == "":
		return "", apperr.Invalid("api_key is required")
	case len(v) > maxAPIKeyLen:
		return "", apperr.Invalid("api_key is too long (at most %d bytes)", maxAPIKeyLen)
	case !utf8.ValidString(v):
		return "", apperr.Invalid("api_key must be valid UTF-8")
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return "", apperr.Invalid("api_key contains control characters")
		}
	}
	return v, nil
}

// ValidateConfig checks transcription settings against schema constraints,
// provider/adapter rules, and endpoint SSRF policy.
func ValidateConfig(ctx context.Context, in ConfigInput, allowPrivate bool, lookup HostLookup) (ValidatedConfig, error) {
	out := ValidatedConfig{
		Enabled:         in.Enabled,
		Provider:        trimOpt(in.Provider),
		Adapter:         trimOpt(in.Adapter),
		Model:           trimOpt(in.Model),
		BaseURL:         trimOpt(in.BaseURL),
		Region:          trimOpt(in.Region),
		MaxOutputTokens: in.MaxOutputTokens,
		Temperature:     in.Temperature,
		ReasoningEffort: trimOpt(in.ReasoningEffort),
		Concurrency:     in.Concurrency,
	}
	if out.Concurrency == 0 {
		out.Concurrency = DefaultConcurrency
	}
	if out.Concurrency < MinConcurrency || out.Concurrency > MaxConcurrency {
		return ValidatedConfig{}, apperr.Invalid("concurrency must be between %d and %d", MinConcurrency, MaxConcurrency)
	}
	if out.MaxOutputTokens != nil && (*out.MaxOutputTokens < MinOutputTokens || *out.MaxOutputTokens > MaxOutputTokens) {
		return ValidatedConfig{}, apperr.Invalid("max_output_tokens must be between %d and %d", MinOutputTokens, MaxOutputTokens)
	}
	if out.Temperature != nil && (*out.Temperature < 0 || *out.Temperature > 2) {
		return ValidatedConfig{}, apperr.Invalid("temperature must be between 0 and 2")
	}
	if out.ReasoningEffort != nil {
		switch *out.ReasoningEffort {
		case "minimal", "low", "medium", "high":
		default:
			return ValidatedConfig{}, apperr.Invalid("reasoning_effort must be minimal, low, medium, or high")
		}
	}

	hasModel := out.Provider != nil || out.Adapter != nil || out.Model != nil
	if out.Enabled && !hasModel {
		return ValidatedConfig{}, apperr.Invalid("provider, adapter, and model are required when transcription is enabled")
	}
	if !hasModel {
		if out.BaseURL != nil || out.Region != nil {
			return ValidatedConfig{}, apperr.Invalid("provider, adapter, and model must be chosen before setting base_url or region")
		}
		return out, nil
	}

	if out.Provider == nil || out.Model == nil {
		return ValidatedConfig{}, apperr.Invalid("provider and model are required together")
	}
	spec, ok := FindProvider(*out.Provider)
	if !ok {
		return ValidatedConfig{}, apperr.Invalid("unknown provider %q", *out.Provider)
	}
	if out.Adapter == nil {
		def := spec.DefaultAdapter
		out.Adapter = &def
	}
	if !slices.Contains(spec.Adapters, *out.Adapter) {
		return ValidatedConfig{}, apperr.Invalid("adapter %q is not supported by provider %q", *out.Adapter, spec.ID)
	}
	if utf8.RuneCountInString(*out.Model) > maxModelLen {
		return ValidatedConfig{}, apperr.Invalid("model is too long (at most %d characters)", maxModelLen)
	}
	if out.BaseURL != nil {
		if !spec.SupportsBaseURL {
			return ValidatedConfig{}, apperr.Invalid("provider %q does not accept a custom base_url", spec.ID)
		}
		cleanURL, err := ValidateEndpoint(ctx, *out.BaseURL, allowPrivate, lookup)
		if err != nil {
			return ValidatedConfig{}, err
		}
		out.BaseURL = &cleanURL
	}
	if out.Region != nil {
		if !spec.RequiresRegion {
			return ValidatedConfig{}, apperr.Invalid("region is accepted only for bedrock")
		}
		if utf8.RuneCountInString(*out.Region) > maxRegionLen {
			return ValidatedConfig{}, apperr.Invalid("region is too long (at most %d characters)", maxRegionLen)
		}
	} else if out.Enabled && spec.RequiresRegion {
		return ValidatedConfig{}, apperr.Invalid("region is required for bedrock when enabled")
	}
	return out, nil
}

// ValidateEndpoint checks that rawURL is an http/https URL safe from SSRF when
// allowPrivate is false.
func ValidateEndpoint(ctx context.Context, rawURL string, allowPrivate bool, lookup HostLookup) (string, error) {
	v := strings.TrimSpace(rawURL)
	if v == "" {
		return "", apperr.Invalid("base_url cannot be blank")
	}
	if len(v) > maxBaseURLLen {
		return "", apperr.Invalid("base_url is too long (at most %d characters)", maxBaseURLLen)
	}
	if strings.ContainsAny(v, " \t\r\n") {
		return "", apperr.Invalid("base_url must not contain whitespace")
	}
	u, err := url.Parse(v)
	switch {
	case err != nil:
		return "", apperr.Invalid("base_url is not a valid URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return "", apperr.Invalid("base_url must use http or https")
	case u.Opaque != "" || u.Hostname() == "":
		return "", apperr.Invalid("base_url must name a host")
	case u.User != nil || u.Fragment != "":
		return "", apperr.Invalid("base_url must not include credentials or a fragment")
	}

	if allowPrivate {
		return v, nil
	}
	if u.Scheme != "https" {
		return "", apperr.Invalid("base_url must use https unless private endpoints are allowed").With("reason", "address_not_allowed")
	}
	host := u.Hostname()
	if sso.Loopback(host) {
		return "", apperr.Invalid("base_url must not target a loopback host").With("reason", "address_not_allowed")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !sso.Public(addr.Unmap()) {
			return "", apperr.Invalid("base_url must target a public IP address").With("reason", "address_not_allowed")
		}
		return v, nil
	}
	if lookup == nil {
		lookup = defaultLookup
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := lookup(lookupCtx, host)
	if err != nil || len(addrs) == 0 {
		return "", apperr.Invalid("base_url host could not be resolved to a public address").With("reason", "address_not_allowed")
	}
	for _, a := range addrs {
		if !sso.Public(a.Unmap()) {
			return "", apperr.Invalid("base_url resolves to a non-public address").With("reason", "address_not_allowed")
		}
	}
	return v, nil
}
