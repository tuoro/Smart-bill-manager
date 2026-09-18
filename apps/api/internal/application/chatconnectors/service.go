// Package chatconnectors 管理各工作区的聊天机器人凭据：新增、修改、检测、启用。
// 与 providers 同一套做法：密文只在这里解密，界面只看得到「已设置」。
//
// 一个工作区可以接多个机器人应用——多家企业各用自己的钉钉时各配一个。
package chatconnectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

// CredentialProbe 只回答一个问题：这对凭据能不能从平台换到 access token。
// 不建长连接——检测应当是幂等、秒级、可反复点的。
type CredentialProbe interface {
	Probe(ctx context.Context, platform, appKey, appSecret string) error
}

// Runtime 是正在运行的连接集合；启用/停用/换凭据都要同步到它，不用重启进程。
type Runtime interface {
	Start(connector domain.ChatConnector, appSecret string)
	Stop(connectorID string)
}

type Cipher interface {
	Encrypt(plaintext []byte) ([]byte, error)
	Decrypt(ciphertext []byte) ([]byte, error)
}

type Service struct {
	repository ports.ChatConnectorRepository
	tx         ports.TransactionManager
	cipher     Cipher
	probe      CredentialProbe
	runtime    Runtime
	ids        ports.IDGenerator
	clock      ports.Clock
	logger     *slog.Logger
}

func NewService(
	repository ports.ChatConnectorRepository,
	tx ports.TransactionManager,
	cipher Cipher,
	probe CredentialProbe,
	runtime Runtime,
	ids ports.IDGenerator,
	clock ports.Clock,
	logger *slog.Logger,
) Service {
	return Service{repository: repository, tx: tx, cipher: cipher, probe: probe, runtime: runtime,
		ids: ids, clock: clock, logger: logger}
}

// Public 是能给界面看的形状：不含密文，只说有没有。
type Public struct {
	ID               string
	Platform         string
	DisplayName      string
	CorpID           string
	AppKey           string
	HasSecret        bool
	DetectionStatus  string
	DetectionAt      *time.Time
	DetectionMessage string
	Active           bool
	Version          int64
	UpdatedAt        time.Time
}

func public(c domain.ChatConnector) Public {
	return Public{
		ID: c.ID, Platform: c.Platform, DisplayName: c.DisplayName, CorpID: c.CorpID,
		AppKey: c.AppKey, HasSecret: len(c.EncryptedAppSecret) > 0,
		DetectionStatus: c.DetectionStatus, DetectionAt: c.DetectionCheckedAt, DetectionMessage: c.DetectionMessage,
		Active: c.Active, Version: c.Version, UpdatedAt: c.UpdatedAt,
	}
}

// Credentials 是新增或修改时提交的内容。AppSecret 留空表示沿用已保存的那把：
// 只想改名字或 AppKey 时不必再去开放平台翻一遍密钥。新增时不可留空。
type Credentials struct {
	DisplayName string
	AppKey      string
	AppSecret   []byte
}

func (c Credentials) validate(requireSecret bool) error {
	if len([]rune(strings.TrimSpace(c.DisplayName))) > 100 {
		return domain.NewRuleError("invalid_chat_display_name", "名称不能超过 100 个字符", domain.ErrInvalidInput)
	}
	appKey := strings.TrimSpace(c.AppKey)
	if appKey == "" || len(appKey) > 200 {
		return domain.NewRuleError("invalid_chat_app_key", "AppKey 长度必须为 1–200 个字符", domain.ErrInvalidInput)
	}
	if len(c.AppSecret) > 512 || (requireSecret && len(c.AppSecret) == 0) {
		return domain.NewRuleError("invalid_chat_app_secret", "AppSecret 长度不正确", domain.ErrInvalidInput)
	}
	return nil
}

func (s Service) List(ctx context.Context, tenant domain.TenantContext, platform string) ([]Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return nil, err
	}
	if !domain.ValidChatPlatform(platform) {
		return nil, fmt.Errorf("%w: unsupported platform", domain.ErrInvalidInput)
	}
	items, err := s.repository.ListChatConnectors(ctx, tenant.TenantID, platform)
	if err != nil {
		return nil, err
	}
	result := make([]Public, 0, len(items))
	for _, item := range items {
		result = append(result, public(item))
	}
	return result, nil
}

func (s Service) Get(ctx context.Context, tenant domain.TenantContext, id string) (Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return Public{}, err
	}
	c, err := s.repository.GetChatConnector(ctx, tenant.TenantID, id)
	if err != nil {
		return Public{}, err
	}
	return public(c), nil
}

// Create 新增一个机器人应用。新凭据从 pending 开始，检测通过才能启用。
func (s Service) Create(ctx context.Context, tenant domain.TenantContext, platform string, input Credentials) (Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return Public{}, err
	}
	if !domain.ValidChatPlatform(platform) {
		return Public{}, fmt.Errorf("%w: unsupported platform", domain.ErrInvalidInput)
	}
	if err := input.validate(true); err != nil {
		return Public{}, err
	}
	encrypted, err := s.cipher.Encrypt(input.AppSecret)
	if err != nil {
		return Public{}, fmt.Errorf("encrypt app secret: %w", err)
	}
	id, err := s.ids.NewID()
	if err != nil {
		return Public{}, fmt.Errorf("generate chat connector id: %w", err)
	}
	now := s.clock.Now()
	record := domain.ChatConnector{
		ID: id, TenantID: tenant.TenantID, Platform: platform,
		DisplayName: strings.TrimSpace(input.DisplayName), AppKey: strings.TrimSpace(input.AppKey),
		EncryptedAppSecret: encrypted, UpdatedByUserID: tenant.UserID, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.InsertChatConnector(ctx, record)
	}); err != nil {
		return Public{}, err
	}
	return s.Get(ctx, tenant, id)
}

// Update 修改名称或凭据。保存即重置：检测回到 pending、启用清零、正在跑的连接
// 停掉——新凭据没验过就不该有连接在用它。
func (s Service) Update(ctx context.Context, tenant domain.TenantContext, id string, input Credentials) (Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return Public{}, err
	}
	if err := input.validate(false); err != nil {
		return Public{}, err
	}
	existing, err := s.repository.GetChatConnector(ctx, tenant.TenantID, id)
	if err != nil {
		return Public{}, err
	}
	encrypted := existing.EncryptedAppSecret
	if len(input.AppSecret) > 0 {
		encrypted, err = s.cipher.Encrypt(input.AppSecret)
		if err != nil {
			return Public{}, fmt.Errorf("encrypt app secret: %w", err)
		}
	}
	record := existing
	record.DisplayName = strings.TrimSpace(input.DisplayName)
	record.AppKey = strings.TrimSpace(input.AppKey)
	record.EncryptedAppSecret = encrypted
	record.UpdatedByUserID = tenant.UserID
	record.UpdatedAt = s.clock.Now()
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.UpdateChatConnectorCredentials(ctx, record, existing.Version)
	}); err != nil {
		return Public{}, err
	}
	s.runtime.Stop(id)
	return s.Get(ctx, tenant, id)
}

// Detect 拿凭据去平台换一次 token。结果连同可展示的原因写回，成败都记。
func (s Service) Detect(ctx context.Context, tenant domain.TenantContext, id string) (Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return Public{}, err
	}
	c, err := s.repository.GetChatConnector(ctx, tenant.TenantID, id)
	if err != nil {
		return Public{}, err
	}
	status, message := domain.ChatConnectorDetectionPassed, "凭据有效"
	secret, err := s.cipher.Decrypt(c.EncryptedAppSecret)
	if err != nil {
		// 主密钥换过（例如从备份恢复到另一台机器）时密文解不开。如实记下，
		// 让管理员知道要重新保存密钥，而不是报一个笼统的内部错误。
		status, message = domain.ChatConnectorDetectionFailed, undecryptableMessage
	} else {
		defer clear(secret)
		if probeErr := s.probe.Probe(ctx, c.Platform, c.AppKey, string(secret)); probeErr != nil {
			status, message = domain.ChatConnectorDetectionFailed, safeProbeMessage(probeErr)
		}
	}
	now := s.clock.Now()
	// 已启用的机器人检测失败时一并停用：表约束要求启用的凭据必须检测通过，何况
	// 凭据已经失效，连接留着也收不到东西。
	stop := c.Active && status != domain.ChatConnectorDetectionPassed
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		if stop {
			if err := t.SetChatConnectorActive(ctx, tenant.TenantID, id, false, c.Version, now); err != nil {
				return err
			}
		}
		return t.RecordChatConnectorDetection(ctx, tenant.TenantID, id, status, message, c.Version, now)
	}); err != nil {
		return Public{}, err
	}
	if stop {
		s.runtime.Stop(id)
	}
	return s.Get(ctx, tenant, id)
}

const undecryptableMessage = "保存的 AppSecret 无法解密，请重新填写并保存"

// Activate 只接受检测通过的凭据（数据库约束同样如此），并立即拉起连接。
func (s Service) Activate(ctx context.Context, tenant domain.TenantContext, id string) (Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return Public{}, err
	}
	c, err := s.repository.GetChatConnector(ctx, tenant.TenantID, id)
	if err != nil {
		return Public{}, err
	}
	if c.DetectionStatus != domain.ChatConnectorDetectionPassed {
		return Public{}, domain.ChatConnectorDetectionRequired()
	}
	secret, err := s.cipher.Decrypt(c.EncryptedAppSecret)
	if err != nil {
		return Public{}, domain.NewRuleError("chat_connector_secret_unreadable", undecryptableMessage, domain.ErrConflict)
	}
	defer clear(secret)
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.SetChatConnectorActive(ctx, tenant.TenantID, id, true, c.Version, s.clock.Now())
	}); err != nil {
		return Public{}, err
	}
	s.runtime.Start(c, string(secret))
	return s.Get(ctx, tenant, id)
}

func (s Service) Deactivate(ctx context.Context, tenant domain.TenantContext, id string) (Public, error) {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return Public{}, err
	}
	c, err := s.repository.GetChatConnector(ctx, tenant.TenantID, id)
	if err != nil {
		return Public{}, err
	}
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.SetChatConnectorActive(ctx, tenant.TenantID, id, false, c.Version, s.clock.Now())
	}); err != nil {
		return Public{}, err
	}
	s.runtime.Stop(id)
	return s.Get(ctx, tenant, id)
}

// Delete 移除整条凭据：连接停掉、密文一并消失。已绑定的成员不受影响。
func (s Service) Delete(ctx context.Context, tenant domain.TenantContext, id string) error {
	if err := tenant.Require(domain.CapabilityProvidersManage); err != nil {
		return err
	}
	c, err := s.repository.GetChatConnector(ctx, tenant.TenantID, id)
	if err != nil {
		return err
	}
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.DeleteChatConnector(ctx, tenant.TenantID, id, c.Version)
	}); err != nil {
		return err
	}
	s.runtime.Stop(id)
	return nil
}

// LearnCorp 记下机器人应用所属的企业。连接器在收到回调时调用；已经记过、或这期间
// 换了 AppKey 就不动。迁移前的那个机器人学到企业时，顺带把存量绑定一次性补齐。
func (s Service) LearnCorp(ctx context.Context, connectorID, appKey, corpID string) error {
	if connectorID == "" || appKey == "" || corpID == "" || len(corpID) > 200 {
		return nil
	}
	return s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.LearnChatConnectorCorp(ctx, connectorID, appKey, corpID)
	})
}

// StartActive 在进程启动时把所有已启用的连接拉起来。某一个解不开密钥只跳过它
// 并记下原因：一家企业的机器人坏了，不该让整个服务起不来、网页也打不开。
func (s Service) StartActive(ctx context.Context) error {
	items, err := s.repository.ListActiveChatConnectors(ctx)
	if err != nil {
		return err
	}
	for _, c := range items {
		secret, err := s.cipher.Decrypt(c.EncryptedAppSecret)
		if err != nil {
			s.logger.Error("chat connector secret unreadable; skipped", "connector", c.ID, "tenant", c.TenantID)
			if recordErr := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
				if err := t.SetChatConnectorActive(ctx, c.TenantID, c.ID, false, c.Version, s.clock.Now()); err != nil {
					return err
				}
				return t.RecordChatConnectorDetection(ctx, c.TenantID, c.ID, domain.ChatConnectorDetectionFailed,
					undecryptableMessage, c.Version, s.clock.Now())
			}); recordErr != nil {
				s.logger.Warn("record unreadable chat connector failed", "connector", c.ID, "error", recordErr)
			}
			continue
		}
		s.runtime.Start(c, string(secret))
		clear(secret)
	}
	return nil
}

// 探测失败的原因要能给用户看，但不能把平台返回的原始报文（可能含凭据片段）照抄出去。
func safeProbeMessage(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "连接钉钉超时"
	case errors.Is(err, ErrCredentialsRejected):
		return "钉钉拒绝了这对 AppKey/AppSecret"
	default:
		return "无法连接钉钉，请检查网络"
	}
}

var ErrCredentialsRejected = errors.New("credentials rejected by platform")
