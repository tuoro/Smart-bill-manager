package ports

import (
	"context"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

type ChatConnectorRepository interface {
	GetChatConnector(ctx context.Context, tenantID, id string) (domain.ChatConnector, error)
	ListChatConnectors(ctx context.Context, tenantID, platform string) ([]domain.ChatConnector, error)
	// 进程启动时要把所有已启用的连接一次拉起来，跨租户读取只在这里发生。
	ListActiveChatConnectors(ctx context.Context) ([]domain.ChatConnector, error)
}

type ChatConnectorTransaction interface {
	// AppKey 已被任何工作区使用时返回 domain.ChatConnectorAppKeyTaken。
	InsertChatConnector(ctx context.Context, connector domain.ChatConnector) error
	// 换凭据即重置：新凭据未经检测，启用状态一并清掉，数据库约束也不允许反过来。
	UpdateChatConnectorCredentials(ctx context.Context, connector domain.ChatConnector, expectedVersion int64) error
	RecordChatConnectorDetection(
		ctx context.Context,
		tenantID, id, status, message string,
		expectedVersion int64,
		now time.Time,
	) error
	SetChatConnectorActive(
		ctx context.Context,
		tenantID, id string,
		active bool,
		expectedVersion int64,
		now time.Time,
	) error
	// 删除即彻底移除这条凭据；密文随行一起消失，不留下"已设置"的空壳。
	DeleteChatConnector(ctx context.Context, tenantID, id string, expectedVersion int64) error
	// 只在尚未学到、且 AppKey 仍是回调来源那个应用时写入：一个企业内部应用只属于
	// 一个企业，学到之后不再变。连接器带着存量标记时，同一事务里把本工作区企业未知
	// 的存量绑定补成这家企业，并撤销标记。
	LearnChatConnectorCorp(ctx context.Context, id, appKey, corpID string) error
}
