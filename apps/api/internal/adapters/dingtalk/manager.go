package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

// Manager 实现 chatconnectors.Runtime：每个机器人应用一条连接，按需起停，不重启进程。
// 一个工作区可以同时跑多条（多家企业各一个机器人）。
type Manager struct {
	ctx     context.Context
	intake  chatintake.Service
	replies TextHandler
	learn   CorpLearner
	logger  *slog.Logger

	mu      sync.Mutex
	running map[string]*runningConnector
}

type runningConnector struct {
	cancel   context.CancelFunc
	tenantID string
	appKey   string
	// 主动发消息要用这个应用的凭据换 token，所以连接跑起来之后把 API 留着。
	api *OpenAPI
	// corpID 是这个应用所属的企业：推给某人的消息必须走他所在企业的应用。
	corpID string
	// legacy 标出迁移前就存在的那个机器人：企业未知的存量绑定只能经它推送。
	legacy bool
	// learning 让同时到达的回调排队等企业学完——第一批消息里的存量绑定要在补齐
	// 之后再认人，否则会被当成未绑定。学失败了下一条回调还会再试。
	learning sync.Mutex
}

// TextHandler 是文本消息的去处：绑定码、确认、作废都在那边判断。
// 用接口而不是直接依赖 chatdialogue，连接器才不至于反过来依赖对话规则。
type TextHandler interface {
	Handle(ctx context.Context, from domain.ChatAddress, text, tenantID string) string
}

// CorpLearner 把「这个应用属于哪个企业」记下来，进程重启后仍然知道往哪推。
type CorpLearner func(ctx context.Context, connectorID, appKey, corpID string) error

func NewManager(ctx context.Context, intake chatintake.Service, logger *slog.Logger) *Manager {
	return &Manager{ctx: ctx, intake: intake, logger: logger, running: map[string]*runningConnector{}}
}

// BindTexts 后绑对话服务：它需要本 Manager 当通知器，本 Manager 需要它处理文本，
// 两者互相引用，只能建完再接。
func (m *Manager) BindTexts(replies TextHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replies = replies
}

func (m *Manager) BindCorpLearner(learn CorpLearner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.learn = learn
}

var errNoConnectorForRecipient = errors.New("no active connector for the recipient's organization")

// Send 实现 ports.ChatNotifier：在收件人的工作区里，找他所在企业的那个正在运行的
// 应用发。连接没启用就发不出去——这与产品一致：没启用的机器人本来就不该开口。
func (m *Manager) Send(ctx context.Context, tenantID string, to domain.ChatAddress, text string) error {
	api := m.pick(tenantID, to.CorpID)
	if api == nil {
		return fmt.Errorf("%w: tenant %s", errNoConnectorForRecipient, tenantID)
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return api.SendText(sendCtx, to.ExternalUserID, text)
}

// pick 只在能确定是收件人所在企业的机器人时才给出：企业已知就要求精确相同；
// 企业未知的存量绑定只走迁移前那个机器人。宁可发不出去，也不能拿另一家企业的
// 机器人发——那家企业里可能恰好有同 userid 的陌生人。
func (m *Manager) pick(tenantID, corpID string) *OpenAPI {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, connector := range m.running {
		if connector.tenantID != tenantID {
			continue
		}
		if corpID != "" && connector.corpID == corpID {
			return connector.api
		}
		if corpID == "" && connector.legacy {
			return connector.api
		}
	}
	return nil
}

// Start 幂等：同一个应用重复启动会先停掉旧连接——换了凭据的情况正是如此。
// 取旧、停旧、放新在同一把锁里完成，并发的两次启动不会留下一条谁也停不掉的连接。
func (m *Manager) Start(connector domain.ChatConnector, appSecret string) {
	ctx, cancel := context.WithCancel(m.ctx)
	api := NewOpenAPI(connector.AppKey, appSecret)
	running := &runningConnector{cancel: cancel, tenantID: connector.TenantID, appKey: connector.AppKey, api: api,
		corpID: connector.CorpID, legacy: connector.AdoptsLegacyIdentities}
	m.mu.Lock()
	if previous, ok := m.running[connector.ID]; ok {
		previous.cancel()
	}
	m.running[connector.ID] = running
	replies := m.replies
	m.mu.Unlock()
	logger := m.logger.With("tenant", connector.TenantID, "connector", connector.ID)
	handler := NewHandler(connector.TenantID, m.intake, replies, api, chatbot.NewChatbotReplier(), logger).
		withCorpLearner(func(corpID string) { m.learnCorp(running, connector.ID, corpID) })
	go Run(ctx, connector.AppKey, appSecret, handler, logger)
}

func (m *Manager) Stop(connectorID string) {
	m.mu.Lock()
	connector, ok := m.running[connectorID]
	if ok {
		delete(m.running, connectorID)
	}
	m.mu.Unlock()
	if ok {
		connector.cancel()
	}
}

// learnCorp 在收到回调时记下应用所属的企业。已知就不动；未知时只学一次，同时到达
// 的回调等它学完再往下走。库里写入带上 AppKey：换过应用之后迟到的旧回调写不进去。
func (m *Manager) learnCorp(connector *runningConnector, connectorID, corpID string) {
	connector.learning.Lock()
	defer connector.learning.Unlock()
	m.mu.Lock()
	known := connector.corpID != ""
	learn := m.learn
	m.mu.Unlock()
	if known {
		return
	}
	if learn != nil {
		if err := learn(m.ctx, connectorID, connector.appKey, corpID); err != nil {
			m.logger.Warn("record chat connector corp failed", "connector", connectorID, "error", err)
			return
		}
	}
	m.mu.Lock()
	connector.corpID = corpID
	// 存量绑定已补成这家企业，此后它们按企业精确路由，不再需要存量兜底。
	connector.legacy = false
	m.mu.Unlock()
}
