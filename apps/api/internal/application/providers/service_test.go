package providers

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

func TestProviderInputAndPermissionBoundaries(t *testing.T) {
	service := Service{}
	viewer := domain.TenantContext{TenantID: "tenant", UserID: "user", Role: domain.RoleMember}
	if _, err := service.Create(context.Background(), CreateInput{Tenant: viewer}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("viewer create error = %v", err)
	}
	if _, err := service.Detect(context.Background(), viewer, "config"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("viewer detect error = %v", err)
	}
	if _, err := service.Activate(context.Background(), viewer, "config"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("viewer activate error = %v", err)
	}
	if _, err := service.List(context.Background(), viewer); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("viewer list error = %v", err)
	}
	if _, err := service.Update(context.Background(), UpdateInput{Tenant: viewer, ConfigID: "config"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("viewer update error = %v", err)
	}

	owner := domain.TenantContext{TenantID: "tenant", UserID: "user", Role: domain.RoleOwner}
	if _, err := service.Update(context.Background(), UpdateInput{
		Tenant: owner, ConfigID: "config", BaseURL: "https://provider.example/v1", Model: "model",
		OutputMode:      ports.ProviderOutputModeJSONSchema,
		TemperatureMode: ports.ProviderTemperatureZero,
		ThinkingMode:    ports.ProviderThinkingProviderDefault,
	}); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("update without request id error = %v", err)
	}
	if _, err := service.Update(context.Background(), UpdateInput{
		Tenant: owner, ConfigID: "config", BaseURL: "not-a-url", Model: "model",
		OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: ports.ProviderTemperatureZero, ThinkingMode: ports.ProviderThinkingProviderDefault, RequestID: "request",
	}); err == nil {
		t.Fatal("invalid update URL accepted")
	}
	zero, none := ports.ProviderTemperatureZero, ports.ProviderThinkingProviderDefault
	for _, input := range []CreateInput{
		{Tenant: owner, BaseURL: "not-a-url", APIKey: []byte("key"), Model: "model", OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: zero, ThinkingMode: none},
		{Tenant: owner, BaseURL: "https://provider.example/v1", APIKey: []byte("key"), Model: "", OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: zero, ThinkingMode: none},
		{Tenant: owner, BaseURL: "https://provider.example/v1", APIKey: nil, Model: "model", OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: zero, ThinkingMode: none},
		{Tenant: owner, BaseURL: "https://provider.example/v1", APIKey: []byte("key"), Model: "model", OutputMode: "automatic", TemperatureMode: zero, ThinkingMode: none},
	} {
		if _, err := service.Create(context.Background(), input); err == nil {
			t.Fatalf("invalid provider input accepted: %#v", input)
		}
	}
	// 采样温度只有两种显式选择；「自动」或留空都不认，避免被拒绝后悄悄换一种再试。
	for _, mode := range []string{"", "auto", "0", "PROVIDER_DEFAULT"} {
		create := CreateInput{
			Tenant: owner, BaseURL: "https://provider.example/v1", APIKey: []byte("key"), Model: "model",
			OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: mode, ThinkingMode: none,
		}
		update := UpdateInput{
			Tenant: owner, ConfigID: "config", BaseURL: "https://provider.example/v1", Model: "model",
			OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: mode, ThinkingMode: none, RequestID: "request",
		}
		for name, err := range map[string]error{
			"create": func() error { _, err := service.Create(context.Background(), create); return err }(),
			"update": func() error { _, err := service.Update(context.Background(), update); return err }(),
		} {
			var rule *domain.RuleError
			if !errors.As(err, &rule) || rule.Code != "invalid_provider_temperature_mode" {
				t.Fatalf("%s with temperature mode %q error = %v", name, mode, err)
			}
		}
	}
	// 深度推理同样只认三种显式选择：存的是发哪个参数，不接受品牌名或「自动」。
	for _, mode := range []string{"", "auto", "off", "kimi", "ENABLE_THINKING_FALSE"} {
		create := CreateInput{
			Tenant: owner, BaseURL: "https://provider.example/v1", APIKey: []byte("key"), Model: "model",
			OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: zero, ThinkingMode: mode,
		}
		update := UpdateInput{
			Tenant: owner, ConfigID: "config", BaseURL: "https://provider.example/v1", Model: "model",
			OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: zero, ThinkingMode: mode, RequestID: "request",
		}
		for name, err := range map[string]error{
			"create": func() error { _, err := service.Create(context.Background(), create); return err }(),
			"update": func() error { _, err := service.Update(context.Background(), update); return err }(),
		} {
			var rule *domain.RuleError
			if !errors.As(err, &rule) || rule.Code != "invalid_provider_thinking_mode" {
				t.Fatalf("%s with thinking mode %q error = %v", name, mode, err)
			}
		}
	}
}

func TestActivationRejectsStaleProviderSchemaCapability(t *testing.T) {
	t.Parallel()

	current := ports.ProviderSchemaIdentity{
		Version: "bill-visible-text-provider/2",
		SHA256:  strings.Repeat("c", 64),
	}
	service := Service{
		repository: providerRepositoryStub{config: ports.ProviderConfig{
			ID: "config", TenantID: "tenant", CapabilityStatus: "passed",
			CapabilitySchemaVersion: "bill-extraction-provider/0",
			CapabilitySchemaSHA256:  strings.Repeat("b", 64),
		}},
		detector: identityDetectorStub{identity: current},
	}
	_, err := service.Activate(context.Background(), domain.TenantContext{
		TenantID: "tenant", UserID: "owner", Role: domain.RoleOwner,
	}, "config")
	var rule *domain.RuleError
	if !errors.As(err, &rule) || rule.Code != "provider_capability_required" {
		t.Fatalf("stale activation error = %#v", err)
	}
}

type providerRepositoryStub struct {
	config ports.ProviderConfig
}

func (stub providerRepositoryStub) ListProviderConfigs(context.Context, string) ([]ports.ProviderConfig, error) {
	return []ports.ProviderConfig{stub.config}, nil
}

func (stub providerRepositoryStub) GetProviderConfig(context.Context, string, string) (ports.ProviderConfig, error) {
	return stub.config, nil
}

type identityDetectorStub struct {
	identity ports.ProviderSchemaIdentity
}

func (stub identityDetectorStub) ProviderSchemaIdentity() ports.ProviderSchemaIdentity {
	return stub.identity
}

func (identityDetectorStub) DetectCapabilities(context.Context, ports.ProviderCredentials) ports.CapabilityResult {
	return ports.CapabilityResult{}
}

func TestNormalizeProviderBaseURL(t *testing.T) {
	valid, err := normalizeBaseURL(" https://provider.example/v1/ ")
	if err != nil || valid != "https://provider.example/v1" {
		t.Fatalf("normalized URL = %q, error=%v", valid, err)
	}
	for _, value := range []string{
		"ftp://provider.example/v1",
		"https://user:pass@provider.example/v1",
		"https://provider.example/v1?debug=true",
		"https://provider.example/v1#fragment",
		"/relative",
	} {
		if _, err := normalizeBaseURL(value); err == nil {
			t.Fatalf("unsafe URL accepted: %s", value)
		}
	}
	config := ports.ProviderConfig{EncryptedAPIKey: []byte("secret")}
	if got := publicConfig(config); len(got.EncryptedAPIKey) != 0 {
		t.Fatal("public provider config retained ciphertext")
	}
}
