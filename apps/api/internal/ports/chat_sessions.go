package ports

import (
	"context"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

// ChatSession 是一次「识别完等你回话」的对话状态，不是业务事实：删掉它不改变
// 任何账目，单据仍在网页待审核队列里。
type ChatSession struct {
	Address  domain.ChatAddress
	TenantID string
	UserID   string
	JobID    string
	// DocumentName 是给人看的称呼，识别完成后是「支付 · 商户 · 金额」这样的摘要。
	DocumentName string
	State        string
	// PlanJSON 是这段对话攒下的决定，形状由对话服务定义，其他层不解释它。
	PlanJSON string
	// ExpectedRevision 是用户在聊天里看到的那一版。确认、作废都只对这一版生效。
	ExpectedRevision int
	// QueuedJobIDs 是对话进行中又识别完的单据，当前这份处理完按顺序推出。
	QueuedJobIDs []string
	Reminded     bool
	StartedAt    time.Time
	UpdatedAt    time.Time
}

// ChatRecipient 是一份单据该把回执推给谁：只有通过聊天投进来的单据才有。
type ChatRecipient struct {
	Identity     domain.ChatIdentity
	JobID        string
	DocumentName string
	JobStatus    domain.JobStatus
	SafeError    string
}

type ChatSessionRepository interface {
	FindChatSession(ctx context.Context, address domain.ChatAddress) (ChatSession, error)
	// FindChatRecipient 回答「这个 Job 的回执发给谁」。单据不是聊天投递的、
	// 或投递人已解绑、已停用时返回 ErrNotFound——静默不推，不是错误。
	FindChatRecipient(ctx context.Context, tenantID, jobID string) (ChatRecipient, error)
	// ListResumableChatJobs 列出这个成员经由聊天投递、仍在等人处理（待审核或被
	// 校验挡住）的单据，最早的在前。供「继续」找回超时或被挤回网页的单据。
	ListResumableChatJobs(ctx context.Context, tenantID, userID string, limit int) ([]ChatRecipient, error)
	// ListStaleChatSessions 取最后一次互动早于 before 的会话，供提醒与超时扫描。
	ListStaleChatSessions(ctx context.Context, before time.Time, limit int) ([]ChatSession, error)
}

type ChatSessionTransaction interface {
	// 一人一条：对话进行中时新单据进队列，不覆盖。已存在时返回 domain.ErrConflict。
	InsertChatSession(ctx context.Context, session ChatSession) error
	// 只更新仍在谈同一份单据的那条会话；单据已换（或会话已没了）返回
	// domain.ErrConflict，调用方据此放弃这次写入，不覆盖别人的进度。
	UpdateChatSession(ctx context.Context, session ChatSession) error
	MarkChatSessionReminded(ctx context.Context, address domain.ChatAddress, jobID string, now time.Time) error
	// 只删谈的正是这份单据的会话。
	DeleteChatSession(ctx context.Context, address domain.ChatAddress, jobID string) error
}

// ChatNotifier 主动给某个外部账号发一条文本——回执、提醒、超时通知都走它。
// 与回复不同，主动发消息没有 sessionWebhook 可用，由平台的主动发消息接口承担；
// 必须用对方所在企业的那个机器人发。
type ChatNotifier interface {
	Send(ctx context.Context, tenantID string, to domain.ChatAddress, text string) error
}
