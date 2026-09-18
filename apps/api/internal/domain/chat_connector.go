package domain

import "time"

const (
	ChatConnectorDetectionPending = "pending"
	ChatConnectorDetectionPassed  = "passed"
	ChatConnectorDetectionFailed  = "failed"
)

// ChatConnector 是一个工作区里的一个机器人应用凭据。一个工作区可以接多个
// （多家企业各一个），AppKey 全局唯一。密文只在服务层解密，对外（HTTP、日志）
// 只暴露 HasSecret。
type ChatConnector struct {
	ID       string
	TenantID string
	// DisplayName 让管理员分得清是哪家企业的机器人，可以留空。
	DisplayName string
	// CorpID 是这个应用所属的企业，收到第一条回调时学到；此前为空。
	CorpID string
	// AdoptsLegacyIdentities 标出迁移前就存在的那个机器人：它学到企业时，把本工作区
	// 企业未知的存量绑定一次性补成这家企业。别的机器人从不认领存量绑定。
	AdoptsLegacyIdentities bool
	Platform               string
	AppKey                 string
	EncryptedAppSecret     []byte
	DetectionStatus        string
	DetectionCheckedAt     *time.Time
	DetectionMessage       string
	Active                 bool
	Version                int64
	UpdatedByUserID        string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

func ChatConnectorDetectionRequired() error {
	return NewRuleError("chat_connector_detection_required", "凭据必须先通过检测才能启用", ErrConflict)
}

func ChatConnectorAppKeyTaken() error {
	return NewRuleError("chat_connector_app_key_taken", "这个 AppKey 已经被使用，同一个机器人应用只能配置一次", ErrConflict)
}
