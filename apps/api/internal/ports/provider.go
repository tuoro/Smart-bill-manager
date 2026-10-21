package ports

import (
	"context"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

const (
	ProviderOutputModeJSONSchema = "json_schema"
	ProviderOutputModeJSONObject = "json_object"
)

// 采样温度的两种显式选择。zero 发送 temperature = 0；provider_default 不发送，
// 留给锁死了温度的模型（传 0 会被拒绝）。不会在被拒绝后自动切换。
const (
	ProviderTemperatureZero            = "zero"
	ProviderTemperatureProviderDefault = "provider_default"
)

// 深度推理的三种显式选择。关闭它没有统一参数，所以存的是发哪个参数：
// enable_thinking=false 或 thinking.type=disabled；provider_default 什么都不发。
const (
	ProviderThinkingProviderDefault = "provider_default"
	ProviderThinkingEnableFalse     = "enable_thinking_false"
	ProviderThinkingTypeDisabled    = "thinking_type_disabled"
)

type SecretCipher interface {
	Encrypt(plaintext []byte) ([]byte, error)
	Decrypt(ciphertext []byte) ([]byte, error)
	Fingerprint(parts ...[]byte) string
}

type ProviderConfig struct {
	ID                      string
	TenantID                string
	BaseURL                 string
	EncryptedAPIKey         []byte
	Model                   string
	OutputMode              string
	TemperatureMode         string
	ThinkingMode            string
	CapabilityStatus        string
	CapabilityCheckedAt     *time.Time
	CapabilitySafeMessage   string
	CapabilitySchemaVersion string
	CapabilitySchemaSHA256  string
	Active                  bool
	Version                 int
	SafeFingerprint         string
	CreatedByUserID         string
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

type ProviderCredentials struct {
	BaseURL                 string
	APIKey                  []byte
	Model                   string
	OutputMode              string
	TemperatureMode         string
	ThinkingMode            string
	Version                 int
	CapabilitySchemaVersion string
	CapabilitySchemaSHA256  string
}

type ProviderSchemaIdentity struct {
	Version string
	SHA256  string
}

type CapabilityResult struct {
	Passed      bool
	SafeMessage string
}

type ProviderDeleteCommand struct {
	TenantID        string
	ConfigID        string
	ActorUserID     string
	AuditEventID    string
	RequestID       string
	ExpectedVersion int
	DeletedAt       time.Time
}

// ProviderUpdateCommand 原地改一组配置的连接参数。改动会把能力检测归零并停用：
// 换了地址、模型或密钥之后，之前那次检测证明的是另一组参数，不能继承。
type ProviderUpdateCommand struct {
	TenantID        string
	ConfigID        string
	BaseURL         string
	EncryptedAPIKey []byte
	Model           string
	OutputMode      string
	TemperatureMode string
	ThinkingMode    string
	SafeFingerprint string
	ActorUserID     string
	AuditEventID    string
	RequestID       string
	ExpectedVersion int
	UpdatedAt       time.Time
}

type ProviderRepository interface {
	ListProviderConfigs(ctx context.Context, tenantID string) ([]ProviderConfig, error)
	GetProviderConfig(ctx context.Context, tenantID, configID string) (ProviderConfig, error)
}

type ProviderDetector interface {
	ProviderSchemaIdentity() ProviderSchemaIdentity
	DetectCapabilities(ctx context.Context, credentials ProviderCredentials) CapabilityResult
}

type PageImage struct {
	PageNumber int
	MIME       string
	Data       []byte
	SHA256     string
}

type BillVisibleTextEnvelope = domain.BillVisibleTextEnvelope

type BillExtractionResult struct {
	Envelope     BillVisibleTextEnvelope
	ResponseHash string
	InputTokens  int
	OutputTokens int
	Latency      time.Duration
}

type PreparedBillExtraction interface {
	RequestHash() string
	ProviderSchemaIdentity() ProviderSchemaIdentity
	Execute(ctx context.Context) (BillExtractionResult, error)
}

type BillExtractor interface {
	ProviderSchemaIdentity() ProviderSchemaIdentity
	Prepare(credentials ProviderCredentials, pages []PageImage) (PreparedBillExtraction, error)
}

type ProviderCallError struct {
	Code           string
	DiagnosticCode string
	SafeMessage    string
	Retryable      bool
	Latency        time.Duration
	Cause          error
}

func (e *ProviderCallError) Error() string {
	return e.Code + ": " + e.SafeMessage
}

func (e *ProviderCallError) Unwrap() error {
	return e.Cause
}
