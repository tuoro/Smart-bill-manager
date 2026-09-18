package dingtalk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

// 回复文案以 docs/design/chat-intake-dialogue.md 为准；改文案先改那份文档。
const (
	replyBound          = "已绑定。以后直接把支付截图或发票发给我即可。"
	replyInvalidCode    = "绑定码无效或已失效，请在网页「账号与密码」重新生成。"
	replyNotLinked      = "还没绑定账号。请先在网页「账号与密码」生成绑定码并发给我。"
	replyForbidden      = "你的账号没有投递单据的权限。"
	replyDuplicate      = "这份文件之前已收过，不再重复识别。还没处理完的话，回复「继续」接着处理。"
	replyUnsupportedMsg = "目前只支持发送图片、PDF，或回复绑定码。"
	replyBadContent     = "这个文件不是图片或 PDF，无法识别。"
	replyTooLarge       = "文件超过 20 MiB，无法接收。"
	replyDownloadFailed = "文件下载失败，请重新发送。"
	replyInternal       = "系统暂时无法处理，请稍后重试。"
	replyWrongTenant    = "你的账号绑定在另一个工作区，请使用那个工作区的机器人。"
	replyGroupChat      = "请在和我的单聊里发单据或回复，群里不处理。"
)

// 钉钉会话类型：1 是单聊，2 是群聊。
const conversationTypeSingle = "1"

// Downloader 与 Replier 是处理器的两条网络边，抽成接口是为了让处理逻辑不依赖
// 真实钉钉就能测：分派、身份、去重、回复文案都在这一层。
type Downloader interface {
	DownloadMessageFile(ctx context.Context, downloadCode string) ([]byte, error)
}

type Replier interface {
	SimpleReplyText(ctx context.Context, sessionWebhook string, content []byte) error
}

type Handler struct {
	// 这条连接属于哪个工作区。发送者绑在别的工作区就拒绝，在写入前。
	tenantID string
	intake   chatintake.Service
	// 文本消息交给对话服务：绑定码、确认、作废都在那边判断，连接器不复制规则。
	texts  TextHandler
	files  Downloader
	reply  Replier
	logger *slog.Logger
	// learnCorp 在见到回调里的机器人企业时调用，由 Manager 负责只记一次。
	learnCorp func(corpID string)
}

func NewHandler(tenantID string, intake chatintake.Service, texts TextHandler, files Downloader, reply Replier, logger *slog.Logger) *Handler {
	return &Handler{tenantID: tenantID, intake: intake, texts: texts, files: files, reply: reply, logger: logger}
}

func (h *Handler) withCorpLearner(learn func(corpID string)) *Handler {
	h.learnCorp = learn
	return h
}

// Handle 是 SDK 回调。无论结果如何都返回成功 ack：处理失败要靠回复告诉用户，
// 而不是让钉钉重投——重投只会让同一份文件再撞一次去重。
func (h *Handler) Handle(ctx context.Context, data *chatbot.BotCallbackDataModel) ([]byte, error) {
	reply := replyGroupChat
	// 只在单聊里办事。群里的回复全群可见：「漏票」「待审核」会把商户和金额念给
	// 所有人听，识别结果却推到单聊，同一份单据的对话被拆成两半；未绑定的人随口
	// 一句话还会被当成绑定码去兑换。群里一律只回这一句，不碰任何数据。
	if data.ConversationType == conversationTypeSingle {
		reply = h.respond(ctx, data)
	}
	if reply != "" {
		if err := h.reply.SimpleReplyText(ctx, data.SessionWebhook, []byte(reply)); err != nil {
			h.logger.Warn("dingtalk reply failed", "msg_id", data.MsgId, "error", err)
		}
	}
	return nil, nil
}

// 发送者标识用「企业 + senderStaffId」：senderStaffId 是企业内稳定的 userid，
// 也是主动发消息接口认的那个，但它只在同一企业内唯一，必须带上企业才不会和
// 另一家企业的人撞在一起。senderId 是会话级的不透明串，换个会话就变，不用。
func (h *Handler) respond(ctx context.Context, data *chatbot.BotCallbackDataModel) string {
	if corp := strings.TrimSpace(data.ChatbotCorpId); corp != "" && h.learnCorp != nil {
		h.learnCorp(corp)
	}
	sender := senderAddress(data)
	switch data.Msgtype {
	case "text":
		return h.texts.Handle(ctx, sender, data.Text.Content, h.tenantID)
	case "file":
		content := contentMap(data.Content)
		name := strings.TrimSpace(stringField(content, "fileName"))
		if name == "" {
			name = synthesizedName("钉钉文件", data.MsgId)
		}
		return h.handleFile(ctx, sender, stringField(content, "downloadCode"), name)
	case "picture":
		content := contentMap(data.Content)
		return h.handleFile(ctx, sender, stringField(content, "downloadCode"), synthesizedName("钉钉图片", data.MsgId))
	default:
		return replyUnsupportedMsg
	}
}

// 单聊里发送者与机器人同属一个企业；个别回调不带发送者企业时退回机器人的企业。
func senderAddress(data *chatbot.BotCallbackDataModel) domain.ChatAddress {
	corp := strings.TrimSpace(data.SenderCorpId)
	if corp == "" {
		corp = strings.TrimSpace(data.ChatbotCorpId)
	}
	return domain.ChatAddress{
		Platform:       domain.ChatPlatformDingTalk,
		CorpID:         corp,
		ExternalUserID: strings.TrimSpace(data.SenderStaffId),
	}
}

func (h *Handler) handleFile(ctx context.Context, sender domain.ChatAddress, downloadCode, name string) string {
	if downloadCode == "" {
		return replyDownloadFailed
	}
	content, err := h.files.DownloadMessageFile(ctx, downloadCode)
	if err != nil {
		if errors.Is(err, ErrFileTooLarge) {
			return replyTooLarge
		}
		h.logger.Warn("dingtalk download failed", "error", err)
		return replyDownloadFailed
	}
	mime := sniffMIME(content)
	if mime == "" {
		return replyBadContent
	}
	// 上传路径要求文件名后缀、声明类型、字节签名三者一致。图片消息钉钉不给文件名，
	// 名字是这里合成的，按探测结果补后缀；文件消息保留钉钉给的名字，后缀撒谎就让
	// 既有校验拒掉，不在这里替它圆场。
	name = ensureExtension(name, mime)
	_, err = h.intake.Receive(ctx, chatintake.Message{
		Platform:       sender.Platform,
		CorpID:         sender.CorpID,
		ExternalUserID: sender.ExternalUserID,
		FileName:       name,
		MIME:           mime,
		Source:         bytes.NewReader(content),
		TenantID:       h.tenantID,
	})
	var duplicate *domain.DuplicateDocumentError
	switch {
	case err == nil:
		return fmt.Sprintf("已收到 %s，正在识别。", name)
	case errors.Is(err, domain.ErrChatSenderNotLinked):
		return replyNotLinked
	case errors.Is(err, chatintake.ErrTenantMismatch):
		return replyWrongTenant
	case errors.As(err, &duplicate):
		return replyDuplicate
	case errors.Is(err, domain.ErrForbidden):
		return replyForbidden
	case errors.Is(err, domain.ErrInvalidInput):
		return ruleMessage(err, replyBadContent)
	default:
		h.logger.Error("dingtalk intake failed", "error", err)
		return replyInternal
	}
}

func contentMap(value any) map[string]any {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	return nil
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func ruleMessage(err error, fallback string) string {
	var rule *domain.RuleError
	if errors.As(err, &rule) && rule.Message != "" {
		return rule.Message
	}
	return fallback
}

// synthesizedName 给没有文件名的消息造一个：钉钉的 MsgId 是 base64 串，直接当文件名
// 会被上传路径的 filepath.Base 从斜杠处截断，只剩下 "H6w==.png" 这种残片。改用它的
// 摘要——文件名安全、同一条消息重投得到同一个名字，也还能顺着摘要查回原消息。
func synthesizedName(prefix, msgID string) string {
	digest := sha256.Sum256([]byte(msgID))
	return prefix + "-" + hex.EncodeToString(digest[:])[:12]
}

func ensureExtension(name, mime string) string {
	if strings.Contains(name, ".") {
		return name
	}
	switch mime {
	case "image/jpeg":
		return name + ".jpg"
	case "image/png":
		return name + ".png"
	case "image/webp":
		return name + ".webp"
	case "application/pdf":
		return name + ".pdf"
	}
	return name
}
