// Package chatdialogue 把「识别完了」变成聊天里的一问一答：推结果卡、改字段、
// 判重复、挑关联，最后收「确认」或「作废」。
//
// 它不自己判断业务，也不自己写库：修订、确认与驳回都走 reviews.Service 的同一条
// 用例，与网页上的按钮完全等价。连接器只负责把文本递进来、把回复送出去。
package chatdialogue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
	insightapp "github.com/tuoro/smart-bill-manager/apps/api/internal/application/insights"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/reviews"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

const (
	// 产品决定：闲置 20 分钟提醒一次（只这一次），闲置 30 分钟收尾放回网页队列。
	// 按最后一次互动计算，正在一问一答的人不会被中途收走。
	RemindAfter = 20 * time.Minute
	ExpireAfter = 30 * time.Minute
	// 一轮扫描最多处理这么多会话，避免单轮无界。
	SweepBatch = 100
	// 「继续」一次最多排进这么多份，其余的仍在网页里。
	resumeLimit = 20

	StateAwaitingDecision      = "awaiting_decision"
	StateAwaitingFieldValue    = "awaiting_field_value"
	StateAwaitingEvidenceQuote = "awaiting_evidence_quote"
	StateAwaitingEvidencePage  = "awaiting_evidence_page"
	StateAwaitingDuplicate     = "awaiting_duplicate"
	StateAwaitingCandidates    = "awaiting_candidates"
	StateAwaitingAmount        = "awaiting_allocation_amount"
)

const (
	replyBound            = "已绑定。以后直接把支付截图或发票发给我即可。"
	replyInvalidCode      = "绑定码无效或已失效，请在网页「账号与密码」重新生成。"
	replyNotLinked        = "还没绑定账号。请先在网页「账号与密码」生成绑定码并发给我。"
	replyWrongTenant      = "这个绑定码属于另一个工作区，请用本工作区生成的绑定码。"
	replyBoundElsewhere   = "你的账号绑定在另一个工作区，请使用那个工作区的机器人。"
	replyNoSession        = "现在没有待确认的单据。直接把支付截图或发票发给我即可。"
	replyUnparsed         = "没看懂。当前可回复：确认 / 编号 / 作废，或回复「菜单」。"
	replyInternal         = "系统忙，请稍后再试。"
	replyDiscarded        = "已作废，不生成记录，原件已删除。"
	replyHandledElsewhere = "这份单据已经在网页上处理完了。"
	replyNeedsResolve     = "还有要判断的项目，请先回复「处理」。"
	replyNothingToResolve = "没有要判断的项目，直接回复「确认」保存即可。"
	replyUnavailableHere  = "这项查询暂时不可用，请到网页查看。"
	replyNothingToCancel  = "现在没有进行中的修改。回复「确认」保存，或「作废」丢弃。"
	replyNothingToResume  = "没有等你处理的单据了。"
)

type Service struct {
	tx       ports.TransactionManager
	sessions ports.ChatSessionRepository
	reviews  reviews.Service
	intake   chatintake.Service
	notifier ports.ChatNotifier
	clock    ports.Clock
	logger   *slog.Logger
	// 同一个人的消息、回执推送与超时扫描串行处理：否则两条消息同时读到旧会话，
	// 后写的会覆盖先写的，「确认」可能落在一份刚被换掉的单据上。部署是单进程，
	// 进程内的锁就够；数据库写入另外带上单据条件兜底。
	locks *addressLocks
	// 菜单里的两项查询。没接上时只是不提供查询，对话本身照常。
	insights InsightQuery
	jobs     JobQuery
}

// InsightQuery 与 JobQuery 只取聊天要用的那一点点，用接口声明清楚边界：
// 对话服务不碰别的读取面。
type InsightQuery interface {
	Query(ctx context.Context, tenant domain.TenantContext, input insightapp.QueryInput) (insightapp.Page, error)
}

type JobQuery interface {
	ListJobs(ctx context.Context, tenant domain.TenantContext, status *domain.JobStatus) ([]ports.JobSummary, error)
}

// WithQueries 接上菜单里的两项查询。
func (s Service) WithQueries(insights InsightQuery, jobs JobQuery) Service {
	s.insights = insights
	s.jobs = jobs
	return s
}

func NewService(
	tx ports.TransactionManager,
	sessions ports.ChatSessionRepository,
	reviewService reviews.Service,
	intake chatintake.Service,
	notifier ports.ChatNotifier,
	clock ports.Clock,
	logger *slog.Logger,
) Service {
	return Service{tx: tx, sessions: sessions, reviews: reviewService, intake: intake,
		notifier: notifier, clock: clock, logger: logger, locks: newAddressLocks()}
}

// ── 推送回执 ──────────────────────────────────────────────────────────────

// Announce 在一份单据识别结束后推回执。不是聊天投进来的单据静默跳过——网页上传
// 的人不该突然收到钉钉消息。
//
// 每份单据都要有一句准确的结局：识别失败说原因并告诉人去哪重试；识别出来了
// （包括被校验挡住、缺字段的）就进对话。手上已有一份在谈时排在后面，不抢占。
func (s Service) Announce(ctx context.Context, tenantID, jobID string) error {
	recipient, err := s.sessions.FindChatRecipient(ctx, tenantID, jobID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock := s.locks.lock(recipient.Identity.Address())
	defer unlock()
	// 锁外读到的地址可能已过时（存量绑定刚补上企业），拿锁后重读一遍。
	recipient, err = s.sessions.FindChatRecipient(ctx, tenantID, jobID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	address := recipient.Identity.Address()

	switch recipient.JobStatus {
	case domain.JobFailed:
		return s.notifier.Send(ctx, tenantID, address, failureMessage(recipient))
	case domain.JobNeedsReview, domain.JobBlocked:
	default:
		// 用户在网页上取消的，他自己知道，不再打扰。
		return nil
	}

	current, err := s.sessions.FindChatSession(ctx, address)
	switch {
	case err == nil && current.JobID == jobID:
		return nil
	case err == nil:
		return s.enqueue(ctx, current, recipient)
	case !errors.Is(err, domain.ErrNotFound):
		return err
	}
	return s.pushAndOpen(ctx, recipient, nil, "")
}

// pushAndOpen 把一份单据的结果卡主动推给用户，推送成功才建会话：卡片没送到，
// 用户接下来的「确认」就不该作用在一份他没见过的单据上。送不到的单据仍在网页，
// 也能在聊天里回「继续」找回。prefix 与卡片同一条消息发出，保证先后顺序。
func (s Service) pushAndOpen(ctx context.Context, recipient ports.ChatRecipient, queue []string, prefix string) error {
	card, session, err := s.prepareSession(ctx, recipient, queue)
	if err != nil {
		return err
	}
	if err := s.notifier.Send(ctx, recipient.Identity.TenantID, recipient.Identity.Address(), prefix+card); err != nil {
		return err
	}
	return s.insertSession(ctx, session)
}

func failureMessage(recipient ports.ChatRecipient) string {
	reason := "识别失败"
	if recipient.SafeError != "" {
		reason = "识别失败：" + recipient.SafeError
	}
	// 不让人重发同一个文件：同样的字节会被判为重复。重试在网页上点一下即可。
	return recipient.DocumentName + " " + reason + "。\n可到网页「AI 收件箱」点「重试」，或者重新拍一张清楚的发给我。"
}

// enqueue 把新识别完的单据排在当前对话后面，并告诉用户它到了。
func (s Service) enqueue(ctx context.Context, current ports.ChatSession, recipient ports.ChatRecipient) error {
	for _, queued := range current.QueuedJobIDs {
		if queued == recipient.JobID {
			return nil
		}
	}
	current.QueuedJobIDs = append(current.QueuedJobIDs, recipient.JobID)
	// 排队不算用户的互动，不推迟闲置提醒。
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.UpdateChatSession(ctx, current)
	}); err != nil {
		return err
	}
	title := recipient.DocumentName
	if review, err := s.reviews.Get(ctx, recipient.Identity.TenantContext(), recipient.JobID); err == nil {
		title = documentTitle(review, recipient.DocumentName)
	}
	return s.notifier.Send(ctx, recipient.Identity.TenantID, current.Address, fmt.Sprintf(
		"%s 识别完了，排在当前这份后面（排队 %d 份）。处理完「%s」会接着推给你。",
		title, len(current.QueuedJobIDs), current.DocumentName))
}

// prepareSession 读出单据的当前一版，拼好结果卡和会话，但还不落库。
func (s Service) prepareSession(ctx context.Context, recipient ports.ChatRecipient, queue []string) (string, ports.ChatSession, error) {
	review, err := s.reviews.Get(ctx, recipient.Identity.TenantContext(), recipient.JobID)
	if err != nil {
		return "", ports.ChatSession{}, err
	}
	now := s.clock.Now()
	session := ports.ChatSession{
		Address: recipient.Identity.Address(), TenantID: recipient.Identity.TenantID, UserID: recipient.Identity.UserID,
		JobID: recipient.JobID, DocumentName: documentTitle(review, recipient.DocumentName),
		State: StateAwaitingDecision, PlanJSON: plan{}.encode(), ExpectedRevision: review.Revision,
		QueuedJobIDs: queue, StartedAt: now, UpdatedAt: now,
	}
	return renderCard(review, session.DocumentName, plan{}), session, nil
}

func (s Service) insertSession(ctx context.Context, session ports.ChatSession) error {
	return s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.InsertChatSession(ctx, session)
	})
}

// ── 收消息 ────────────────────────────────────────────────────────────────

// Handle 处理一条文本消息：没绑定就当绑定码，绑定了就当对当前单据的答复。
// connectorTenantID 是消息所经机器人的工作区。
func (s Service) Handle(ctx context.Context, from domain.ChatAddress, text, connectorTenantID string) string {
	text = strings.TrimSpace(text)
	if from.ExternalUserID == "" {
		return replyNotLinked
	}
	unlock := s.locks.lock(from)
	defer unlock()

	// 每条消息都重新认一遍人：停用的成员、绑在别的工作区的人，一律在这里挡住，
	// 权限按他此刻的真实角色算。聊天里能做的事不超过他在网页上能做的事。
	identity, err := s.intake.FindIdentity(ctx, from)
	switch {
	case errors.Is(err, domain.ErrChatSenderNotLinked):
		return s.redeem(ctx, from, text, connectorTenantID)
	case err != nil:
		s.logger.Error("chat identity lookup failed", "error", err)
		return replyInternal
	case connectorTenantID != "" && identity.TenantID != connectorTenantID:
		return replyBoundElsewhere
	}
	tenant := identity.TenantContext()
	// 存量绑定刚补上企业时地址会变，会话随之级联；此后一律用认出来的地址。
	from = identity.Address()

	session, err := s.sessions.FindChatSession(ctx, from)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return s.handleIdle(ctx, tenant, identity, text)
	case err != nil:
		s.logger.Error("chat session lookup failed", "error", err)
		return replyInternal
	}
	// 任何一句话都算互动：只读的查询、写错格式的回复也一样，闲置计时从这里重来。
	if err := s.update(ctx, session); err != nil {
		s.logger.Warn("touch chat session failed", "error", err)
	}
	if reply, handled := s.menuCommand(ctx, tenant, text); handled {
		return reply
	}
	review, err := s.reviews.Get(ctx, tenant, session.JobID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !awaitingReview(review)) {
		return s.advance(ctx, tenant, session, replyHandledElsewhere+"\n")
	}
	if err != nil {
		s.logger.Error("chat review lookup failed", "job", session.JobID, "error", err)
		return replyInternal
	}
	// 用户在聊天里看到的是 ExpectedRevision 那一版。单据在别处被改过，就把新的一版
	// 摆给他重看，之前攒的判断一并作废——确认与作废都只能作用在他看过的那一版上。
	if review.Revision != session.ExpectedRevision {
		return s.backToCard(ctx, session, review, plan{}, "这份单据刚在别处被修改过，请重新核对：\n")
	}
	// 作废在任何一步都能说，包括改字段改到一半。
	if isAny(text, "作废", "丢弃", "删除") {
		return s.reject(ctx, tenant, session)
	}
	current := decodePlan(session.PlanJSON)
	if session.State != StateAwaitingDecision {
		return s.handleSubstep(ctx, tenant, session, review, current, text)
	}
	switch {
	case isMenuRequest(text):
		return renderMenu(&session, &review, current)
	case isAny(text, "继续"):
		return renderCard(review, session.DocumentName, current)
	case isAny(text, "取消", "返回"):
		return replyNothingToCancel
	case isAny(text, "确认", "确定", "保存"):
		if review.Status == domain.ClaimBlocked {
			return blockedReply(review)
		}
		if !current.resolved(review) {
			return replyNeedsResolve
		}
		return s.confirm(ctx, tenant, session, review, current)
	case isAny(text, "处理", "逐项处理"):
		return s.startResolving(ctx, session, review, current)
	default:
		if indexes, ok := parseFieldNumbers(text, len(visibleFields(review))); ok && len(indexes) == 1 {
			return s.startFieldEdit(ctx, session, review, current, indexes[0])
		}
		return replyUnparsed
	}
}

// handleSubstep 处理正在进行中的某一步：改值、补证据、判重复、挑关联、填金额。
// 每一步都有退路：「取消」回到结果卡什么都不改，「菜单」照常可用，误回的
// 「确认」只提示一句，绝不被当成字段值写进去。
func (s Service) handleSubstep(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	switch {
	case isAny(text, "取消", "返回"):
		current = resetPending(current)
		// 挑候选、填金额这两步取消，连同还没分出去的关联决定一起撤掉：留下一个
		// 「已决定关联、却一张没分」的计划，确认时会被拒绝，聊天里就卡死了。
		if session.State == StateAwaitingCandidates || session.State == StateAwaitingAmount {
			current = resetAssociation(current)
		}
		return s.backToCard(ctx, session, review, current, "已取消，什么都没改。\n")
	case isMenuRequest(text):
		return renderMenu(&session, &review, current)
	case isReservedWord(text):
		// 命令词绝不当成字段值、原文或判断：「继续」「处理」这类词写进商户名，
		// 或当成票面原文作了证据，都是与原件不符的记录。
		return "你正在" + substepName(session.State, current) + "。回复要填的内容，或回复「取消」回到结果卡。"
	}
	switch session.State {
	case StateAwaitingFieldValue:
		return s.applyFieldValue(ctx, tenant, session, review, current, text)
	case StateAwaitingEvidenceQuote:
		return s.applyEvidenceQuote(ctx, tenant, session, review, current, text)
	case StateAwaitingEvidencePage:
		return s.applyEvidencePage(ctx, tenant, session, review, current, text)
	case StateAwaitingDuplicate:
		return s.answerDuplicate(ctx, tenant, session, review, current, text)
	case StateAwaitingCandidates:
		return s.answerCandidates(ctx, session, review, current, text)
	case StateAwaitingAmount:
		return s.answerAmount(ctx, session, review, current, text)
	default:
		return s.backToCard(ctx, session, review, current, "")
	}
}

func substepName(state string, current plan) string {
	switch state {
	case StateAwaitingFieldValue, StateAwaitingEvidenceQuote, StateAwaitingEvidencePage:
		return "填「" + fieldLabel(current.FieldPath) + "」"
	case StateAwaitingDuplicate:
		return "判断疑似重复"
	case StateAwaitingCandidates:
		return "挑选要关联的单据"
	case StateAwaitingAmount:
		return "填分配金额"
	default:
		return "处理这份单据"
	}
}

// 聊天里的命令词。子步骤里收到它们只提示一句，不当成内容。
func isReservedWord(text string) bool {
	return isAny(text, "确认", "确定", "保存", "继续", "处理", "逐项处理", "作废", "丢弃", "删除",
		"漏票", "缺发票", "漏发票", "待审核", "待确认")
}

func resetAssociation(current plan) plan {
	current.Mode = ""
	current.Chosen = nil
	current.ChosenIndex = 0
	current.Allocations = nil
	return current
}

func resetPending(current plan) plan {
	current.FieldPath = ""
	current.PendingValue = nil
	current.PendingRaw = ""
	current.PendingDisplay = ""
	current.PendingQuote = ""
	return current
}

// awaitingReview 回答「这份单据还在等人处理吗」：确认、作废、在网页上处理过的都不算。
func awaitingReview(review ports.ReviewSnapshot) bool {
	return review.Job.Status == domain.JobNeedsReview || review.Job.Status == domain.JobBlocked
}

// 没绑定时文本只可能是绑定码。
func (s Service) redeem(ctx context.Context, from domain.ChatAddress, text, connectorTenantID string) string {
	if text == "" {
		return replyNotLinked
	}
	_, err := s.intake.RedeemBindingCode(ctx, from, text, connectorTenantID)
	switch {
	case err == nil:
		return replyBound
	case errors.Is(err, chatintake.ErrTenantMismatch):
		return replyWrongTenant
	case errors.Is(err, domain.ErrConflict):
		return ruleMessage(err, replyInvalidCode)
	case errors.Is(err, domain.ErrInvalidInput), errors.Is(err, domain.ErrNotFound):
		return replyInvalidCode
	default:
		s.logger.Error("chat binding failed", "error", err)
		return replyInternal
	}
}

// 绑定了但手上没有单据：只剩查询与「继续」。给一句「现在没有待确认的单据」，
// 不去撞「绑定码无效」那条——那句会让已经绑好的人以为自己掉线了。
func (s Service) handleIdle(ctx context.Context, tenant domain.TenantContext, identity domain.ChatIdentity, text string) string {
	if reply, handled := s.menuCommand(ctx, tenant, text); handled {
		return reply
	}
	switch {
	case isMenuRequest(text):
		return renderMenu(nil, nil, plan{})
	case isAny(text, "继续"):
		return s.resume(ctx, identity)
	case isAny(text, "确认", "确定", "保存"):
		return replyNoSession + "\n之前没处理完的单据回复「继续」接着处理。"
	default:
		return replyNoSession + "\n回复「菜单」看还能做什么。"
	}
}

// resume 把这个人经由聊天投递、还在等处理的单据找回来：超时的、没送达的都在这里。
// 最早的一份马上推出，其余排队。
func (s Service) resume(ctx context.Context, identity domain.ChatIdentity) string {
	pending, err := s.sessions.ListResumableChatJobs(ctx, identity.TenantID, identity.UserID, resumeLimit)
	if err != nil {
		s.logger.Error("list resumable chat jobs failed", "error", err)
		return replyInternal
	}
	if len(pending) == 0 {
		return replyNothingToResume
	}
	queue := make([]string, 0, len(pending)-1)
	for _, item := range pending[1:] {
		queue = append(queue, item.JobID)
	}
	prefix := ""
	if len(queue) > 0 {
		prefix = fmt.Sprintf("一共 %d 份等你处理，先看最早的这份：\n", len(pending))
	}
	// 与回执同一个规矩：推送成功才建会话，卡片没送到就不让下一句「确认」生效。
	if err := s.pushAndOpen(ctx, pending[0], queue, prefix); err != nil {
		s.logger.Warn("resume chat job failed", "job", pending[0].JobID, "error", err)
		return "这份单据没能推送出来，请稍后再回「继续」。"
	}
	return ""
}

// menuCommand 处理与当前单据无关的那几条：漏票、待审核。有单据在手时同样可用
// ——查一眼不改变任何状态。
func (s Service) menuCommand(ctx context.Context, tenant domain.TenantContext, text string) (string, bool) {
	switch {
	case isAny(text, "漏票", "缺发票", "漏发票"):
		return s.gapReport(ctx, tenant), true
	case isAny(text, "待审核", "待确认"):
		return s.pendingReport(ctx, tenant), true
	default:
		return "", false
	}
}

// ── 改字段 ────────────────────────────────────────────────────────────────

func (s Service) startFieldEdit(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan, index int) string {
	field := visibleFields(review)[index]
	// AI 识别出了值、却没给出证据的字段极少见；它的值无从对照原件，到网页处理。
	if field.Presence == "present" && len(field.Evidence) == 0 && review.OriginAiRunID != "" {
		return "「" + fieldLabel(field.Path) + "」没有可引用的原件摘录，请到网页修改。"
	}
	current = resetPending(current)
	current.FieldPath = field.Path
	session.State = StateAwaitingFieldValue
	session.PlanJSON = current.encode()
	if err := s.update(ctx, session); err != nil {
		return replyInternal
	}
	var prompt string
	if field.Presence == "present" {
		prompt = "把「" + fieldLabel(field.Path) + "」改成什么？当前 " + formatFieldValue(field, review) + "。"
	} else {
		prompt = "「" + fieldLabel(field.Path) + "」没有识别出来。票面上有的话，回复它的值。"
	}
	if hint := valueFormatHint(field.ValueType); hint != "" {
		prompt += "\n" + hint
	}
	if field.Presence == "present" {
		return prompt + "\n不改就回复「取消」。"
	}
	return prompt + "\n票面上没有就回复「取消」。"
}

func valueFormatHint(valueType string) string {
	switch valueType {
	case "instant":
		return "请按 年-月-日 时:分 回复，24 小时制，例如 2026-09-10 12:30。时区保持不变。"
	case "date":
		return "请按 年-月-日 回复，例如 2026-09-10。"
	case "money_minor":
		return "请写成 12.34 这样的数字。"
	}
	return ""
}

func (s Service) applyFieldValue(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	target, ok := reviewField(review, current.FieldPath)
	if !ok {
		return s.backToCard(ctx, session, review, resetPending(current), "这个字段已经不在当前识别结果里了。\n")
	}
	value, display, err := parseFieldValue(review, target, text)
	if err != nil {
		var bad badValueError
		if errors.As(err, &bad) {
			return bad.message
		}
		return replyInternal
	}
	// 已识别出的字段沿用它原来的证据：只改值，出处仍是 AI 当初摘下的那段原文。
	if target.Presence == "present" {
		return s.revise(ctx, tenant, session, review, current, value, nil, fieldLabel(current.FieldPath)+" → "+display+"。\n")
	}
	// 没识别出来的字段没有出处可沿用，要人对着原件给出原文。
	current.PendingValue = value
	current.PendingRaw = strings.TrimSpace(text)
	current.PendingDisplay = display
	session.State = StateAwaitingEvidenceQuote
	session.PlanJSON = current.encode()
	if err := s.update(ctx, session); err != nil {
		return replyInternal
	}
	return "票面上这一项原文怎么写？照着原件抄过来；和刚才回的一样就回复「同上」。"
}

func (s Service) applyEvidenceQuote(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	quote := strings.TrimSpace(text)
	if isAny(quote, "同上", "一样") {
		quote = current.PendingRaw
	}
	if quote == "" || len([]rune(quote)) > 500 {
		return "原文要 1 到 500 个字，照着原件抄过来即可。"
	}
	current.PendingQuote = quote
	if review.PageCount > 1 {
		session.State = StateAwaitingEvidencePage
		session.PlanJSON = current.encode()
		if err := s.update(ctx, session); err != nil {
			return replyInternal
		}
		return fmt.Sprintf("在原件第几页？回复页码 1–%d。", review.PageCount)
	}
	return s.reviseWithManualEvidence(ctx, tenant, session, review, current, 1)
}

func (s Service) applyEvidencePage(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	page, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || page < 1 || page > review.PageCount {
		return fmt.Sprintf("请回复页码 1–%d。", review.PageCount)
	}
	return s.reviseWithManualEvidence(ctx, tenant, session, review, current, page)
}

func (s Service) reviseWithManualEvidence(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, page int) string {
	evidence := []domain.ManualEvidenceInput{{Page: page, Quote: current.PendingQuote}}
	note := fmt.Sprintf("%s → %s（原件第 %d 页：%s）。\n", fieldLabel(current.FieldPath), current.PendingDisplay, page, current.PendingQuote)
	return s.revise(ctx, tenant, session, review, current, current.PendingValue, evidence, note)
}

// revise 提交一次字段修订，走与网页完全相同的用例。
func (s Service) revise(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, value json.RawMessage, manual []domain.ManualEvidenceInput, note string) string {
	fields := make([]reviews.RevisionFieldInput, 0, len(review.Fields))
	for _, field := range review.Fields {
		// document_type 由修订的独立属性承载，不能混在字段列表里。
		if field.Path == "document_type" {
			continue
		}
		entry := reviews.RevisionFieldInput{
			Path: field.Path, ValueType: field.ValueType, Presence: field.Presence, Value: field.Value,
		}
		for _, evidence := range field.Evidence {
			entry.EvidenceIDs = append(entry.EvidenceIDs, evidence.ID)
		}
		if field.Path == current.FieldPath {
			entry.Value = value
			entry.Presence = "present"
			entry.ManualEvidence = manual
		}
		fields = append(fields, entry)
	}
	updated, err := s.reviews.Revise(ctx, tenant, session.JobID, reviews.RevisionInput{
		ExpectedRevision:          review.Revision,
		ExpectedOptimisticVersion: review.OptimisticVersion,
		DocumentType:              review.DocumentType,
		Fields:                    fields,
	})
	if err != nil {
		var rule *domain.RuleError
		if errors.As(err, &rule) {
			// 规则拒绝时回到结果卡而不是停在这一步：否则下一句话还会撞同一条规则。
			return s.backToCard(ctx, session, review, resetPending(current), rule.Message+"\n")
		}
		return s.decisionError(err, session)
	}
	// 修订换了一版 Claim，重复候选与关联候选都重算过，之前攒的决定随之作废。
	return s.backToCard(ctx, session, updated, plan{}, note)
}

func reviewField(review ports.ReviewSnapshot, path string) (ports.ReviewField, bool) {
	for _, field := range review.Fields {
		if field.Path == path {
			return field, true
		}
	}
	return ports.ReviewField{}, false
}

// ── 逐项判断 ──────────────────────────────────────────────────────────────

func (s Service) startResolving(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan) string {
	if current.resolved(review) {
		return replyNothingToResolve
	}
	return s.nextQuestion(ctx, session, review, current, "")
}

// nextQuestion 推进到下一个待判断项：先判重复，再挑关联，都判完回到结果卡。
func (s Service) nextQuestion(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan, prefix string) string {
	if len(current.Duplicates) < len(review.DuplicateCandidates) {
		candidate := review.DuplicateCandidates[len(current.Duplicates)]
		current.DuplicateIndex = len(current.Duplicates)
		session.State = StateAwaitingDuplicate
		session.PlanJSON = current.encode()
		if err := s.update(ctx, session); err != nil {
			return replyInternal
		}
		return prefix + "疑似重复：" + duplicateLabel(candidate) + "。\n这是同一笔吗？回复「同一笔」作废本次，或「不是」保留为独立记录。"
	}
	if len(review.Candidates) > 0 && current.Mode == "" {
		session.State = StateAwaitingCandidates
		session.PlanJSON = current.encode()
		if err := s.update(ctx, session); err != nil {
			return replyInternal
		}
		return prefix + renderCandidateChoices(review)
	}
	return s.backToCard(ctx, session, review, current, prefix)
}

func (s Service) answerDuplicate(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	if current.DuplicateIndex >= len(review.DuplicateCandidates) {
		return s.backToCard(ctx, session, review, current, "")
	}
	candidate := review.DuplicateCandidates[current.DuplicateIndex]
	switch {
	case isAny(text, "同一笔", "是同一笔", "重复", "是"):
		// 判定为同一笔就等于这份单据不该存在：与「作废」同一条路。
		return s.reject(ctx, tenant, session)
	case isAny(text, "不是", "不同", "保留", "独立"):
		current.Duplicates = append(current.Duplicates, domain.DuplicateResolution{
			CandidateID: candidate.ID, Action: domain.DuplicateKeepDistinct,
		})
		return s.nextQuestion(ctx, session, review, current, "已记为独立记录。\n")
	default:
		return "回复「同一笔」作废本次，或「不是」保留为独立记录；回复「取消」回到结果卡。"
	}
}

func (s Service) answerCandidates(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	if isAny(text, "不关联", "都不关联", "不用", "跳过") {
		current.Mode = "reject_all"
		current.Allocations = nil
		return s.nextQuestion(ctx, session, review, current, "已记为不关联。\n")
	}
	indexes, ok := parseFieldNumbers(text, len(review.Candidates))
	if !ok {
		return "回复编号关联（可多选，如 1,3），或回复「不关联」；回复「取消」回到结果卡。"
	}
	current.Mode = "allocate_candidates"
	current.Chosen = nil
	current.ChosenIndex = 0
	current.Allocations = nil
	for _, index := range indexes {
		current.Chosen = append(current.Chosen, review.Candidates[index].ID)
	}
	// 只挑一张时不必再问金额：能分多少就分多少，说清楚分了多少即可。
	if len(current.Chosen) == 1 {
		candidate := candidateByID(review, current.Chosen[0])
		amount := min64(factAmount(review), candidate.RemainingMinor)
		if amount < 1 {
			return "这张单据已经没有可分配的余额了，请换一张或回复「不关联」。"
		}
		current.Allocations = []domain.AllocationRequest{{CandidateID: candidate.ID, AllocatedMinor: amount}}
		current.Chosen = nil
		return s.nextQuestion(ctx, session, review, current,
			"已关联 "+candidateLabel(candidate)+" "+formatMinorUnits(amount, domain.Currency(candidate.Currency))+"。\n")
	}
	return s.askAmount(ctx, session, review, current, "")
}

func (s Service) askAmount(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan, prefix string) string {
	if current.ChosenIndex >= len(current.Chosen) {
		current.Chosen = nil
		return s.nextQuestion(ctx, session, review, current, prefix)
	}
	session.State = StateAwaitingAmount
	session.PlanJSON = current.encode()
	if err := s.update(ctx, session); err != nil {
		return replyInternal
	}
	remaining := factAmount(review) - allocatedSoFar(current)
	// 本单已经分满，剩下挑中的那几张不可能再分到钱。系统不替人决定「那就不关联了」，
	// 明说情况，由人选。
	if remaining < 1 {
		return fmt.Sprintf("%s本单已经分满，挑中的其余 %d 张不会关联。\n回复「够了」按已分配的保存，或「重选」重新挑选。",
			prefix, len(current.Chosen)-current.ChosenIndex)
	}
	candidate := candidateByID(review, current.Chosen[current.ChosenIndex])
	return prefix + candidateLabel(candidate) + " 分配多少？本单还剩 " +
		formatMinorUnits(remaining, domain.Currency(fieldText(review, "currency"))) +
		"，这张最多可接 " + formatMinorUnits(candidate.RemainingMinor, domain.Currency(candidate.Currency)) + "。"
}

func (s Service) answerAmount(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan, text string) string {
	if current.ChosenIndex >= len(current.Chosen) {
		return s.backToCard(ctx, session, review, current, "")
	}
	switch {
	case isAny(text, "够了", "就这样"):
		if len(current.Allocations) == 0 {
			return "还没分配任何一张。回复金额，或回复「重选」重新挑选。"
		}
		current.Chosen = nil
		return s.nextQuestion(ctx, session, review, current, "")
	case isAny(text, "重选"):
		return s.nextQuestion(ctx, session, review, resetAssociation(current), "")
	}
	remaining := factAmount(review) - allocatedSoFar(current)
	if remaining < 1 {
		return "本单已经分满。回复「够了」按已分配的保存，或「重选」重新挑选。"
	}
	candidate := candidateByID(review, current.Chosen[current.ChosenIndex])
	currency := domain.Currency(fieldText(review, "currency"))
	money, err := domain.ParseMoney(strings.TrimSpace(text), currency)
	if err != nil {
		return "金额要写成 12.34 这样的数字。"
	}
	if money.MinorUnits < 1 || money.MinorUnits > remaining || money.MinorUnits > candidate.RemainingMinor {
		return "分配金额必须大于 0，且不超过本单剩余 " + formatMinorUnits(remaining, currency) +
			" 与这张的可接额度 " + formatMinorUnits(candidate.RemainingMinor, domain.Currency(candidate.Currency)) + "。"
	}
	current.Allocations = append(current.Allocations, domain.AllocationRequest{
		CandidateID: candidate.ID, AllocatedMinor: money.MinorUnits,
	})
	current.ChosenIndex++
	return s.askAmount(ctx, session, review, current,
		"已分配 "+formatMinorUnits(money.MinorUnits, currency)+"。\n")
}

// ── 收尾 ──────────────────────────────────────────────────────────────────

func (s Service) backToCard(ctx context.Context, session ports.ChatSession, review ports.ReviewSnapshot, current plan, prefix string) string {
	current = resetPending(current)
	session.State = StateAwaitingDecision
	session.PlanJSON = current.encode()
	session.ExpectedRevision = review.Revision
	session.DocumentName = documentTitle(review, session.DocumentName)
	if err := s.update(ctx, session); err != nil {
		return replyInternal
	}
	return prefix + renderCard(review, session.DocumentName, current)
}

func (s Service) confirm(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, review ports.ReviewSnapshot, current plan) string {
	input := reviews.ConfirmInput{
		// 只确认用户看过的那一版；在此之后被别人改过，用例会以版本冲突拒绝。
		ExpectedRevision:     session.ExpectedRevision,
		DuplicateResolutions: current.Duplicates,
		IdempotencyKey:       fmt.Sprintf("chat-confirm-%s-%d", session.JobID, session.ExpectedRevision),
		RequestID:            "chat-confirm-" + session.JobID,
	}
	if input.DuplicateResolutions == nil {
		input.DuplicateResolutions = []domain.DuplicateResolution{}
	}
	// 行程凭证没有关联决定；支付与发票必须明确表态。
	if review.DocumentType != domain.DocumentTrip {
		input.Allocations = current.Allocations
		if input.Allocations == nil {
			input.Allocations = []domain.AllocationRequest{}
		}
		switch {
		case len(review.Candidates) == 0:
			input.AssociationMode = reviews.AssociationNoCandidate
		case current.Mode == "allocate_candidates":
			input.AssociationMode = reviews.AssociationAllocateCandidates
		default:
			input.AssociationMode = reviews.AssociationRejectAll
		}
	}
	if _, err := s.reviews.Confirm(ctx, tenant, session.JobID, input); err != nil {
		var rule *domain.RuleError
		if errors.As(err, &rule) {
			return rule.Message
		}
		return s.decisionError(err, session)
	}
	return s.advance(ctx, tenant, session, "已保存。"+summarize(review, session.DocumentName)+"\n")
}

func (s Service) reject(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession) string {
	err := s.reviews.Reject(ctx, tenant, session.JobID, reviews.RejectInput{
		ExpectedRevision: session.ExpectedRevision,
		IdempotencyKey:   fmt.Sprintf("chat-reject-%s-%d", session.JobID, session.ExpectedRevision),
		RequestID:        "chat-reject-" + session.JobID,
	})
	if err != nil {
		return s.decisionError(err, session)
	}
	return s.advance(ctx, tenant, session, replyDiscarded+"\n")
}

// advance 结束当前这份，推出排着的下一份。排着的单据可能已在网页上处理掉，跳过即可。
//
// 下一份的结果卡与本次的回执拼成一条主动推送：推送成功才建会话（与 Announce 同一
// 规矩），而且两段在同一条消息里，先后不会颠倒。推送失败时回执仍经回复送达，并
// 提示用「继续」找回。
func (s Service) advance(ctx context.Context, tenant domain.TenantContext, session ports.ChatSession, prefix string) string {
	if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.DeleteChatSession(ctx, session.Address, session.JobID)
	}); err != nil {
		s.logger.Warn("clear chat session failed", "error", err)
		return strings.TrimRight(prefix, "\n")
	}
	if pushed, err := s.openNextQueued(ctx, tenant, session.QueuedJobIDs, prefix); err != nil {
		s.logger.Warn("push queued chat job failed", "error", err)
		return prefix + "下一份没能推送出来，回复「继续」接着处理。"
	} else if pushed {
		return ""
	}
	return strings.TrimRight(prefix, "\n")
}

// openNextQueued 从队列里找第一份仍在等人处理的单据推出去。没有可推的返回 false。
func (s Service) openNextQueued(ctx context.Context, tenant domain.TenantContext, queue []string, prefix string) (bool, error) {
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		recipient, err := s.sessions.FindChatRecipient(ctx, tenant.TenantID, next)
		if err != nil || (recipient.JobStatus != domain.JobNeedsReview && recipient.JobStatus != domain.JobBlocked) {
			continue
		}
		waiting := ""
		if len(queue) > 0 {
			waiting = fmt.Sprintf("（后面还排着 %d 份）", len(queue))
		}
		return true, s.pushAndOpen(ctx, recipient, queue, prefix+"\n下一份"+waiting+"：\n")
	}
	return false, nil
}

// 决定失败分三种：单据已经不在待审核（多半是网页上先处理了）、版本冲突、其他。
func (s Service) decisionError(err error, session ports.ChatSession) string {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return replyHandledElsewhere
	case errors.Is(err, domain.ErrVersionConflict), errors.Is(err, domain.ErrConflict):
		return "这份单据刚在别处被修改过。回复「继续」看最新的一版。"
	default:
		s.logger.Error("chat decision failed", "job", session.JobID, "error", err)
		return replyInternal
	}
}

// update 写回会话。每次写都算一次互动，闲置计时从这里重新开始。
func (s Service) update(ctx context.Context, session ports.ChatSession) error {
	session.UpdatedAt = s.clock.Now()
	return s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
		return t.UpdateChatSession(ctx, session)
	})
}

// Sweep 跑提醒与超时：闲置 20 分钟提醒一次，闲置 30 分钟结束对话。单据本身不动，
// 它一直都在网页的待审核队列里。
func (s Service) Sweep(ctx context.Context) error {
	now := s.clock.Now()
	stale, err := s.sessions.ListStaleChatSessions(ctx, now.Add(-RemindAfter), SweepBatch)
	if err != nil {
		return err
	}
	for _, candidate := range stale {
		if err := s.sweepOne(ctx, candidate.Address, now); err != nil {
			return err
		}
	}
	return nil
}

func (s Service) sweepOne(ctx context.Context, address domain.ChatAddress, now time.Time) error {
	unlock := s.locks.lock(address)
	defer unlock()
	// 拿到锁之后重读：扫描列表是锁外读的，期间用户可能刚回过话。
	session, err := s.sessions.FindChatSession(ctx, address)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	idle := now.Sub(session.UpdatedAt)
	if idle < RemindAfter {
		return nil
	}
	// 单据已在网页上处理掉：不再催这一份，排着的下一份照常推出——之前答应过
	// 「处理完会接着推给你」。查询出错只跳过本轮，不删会话。
	recipient, err := s.sessions.FindChatRecipient(ctx, session.TenantID, session.JobID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil || (recipient.JobStatus != domain.JobNeedsReview && recipient.JobStatus != domain.JobBlocked) {
		if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
			return t.DeleteChatSession(ctx, session.Address, session.JobID)
		}); err != nil {
			return err
		}
		tenant := domain.TenantContext{TenantID: session.TenantID, UserID: session.UserID}
		if _, err := s.openNextQueued(ctx, tenant, session.QueuedJobIDs, session.DocumentName+" 已在网页上处理完。"); err != nil {
			s.logger.Warn("push queued chat job failed", "error", err)
		}
		return nil
	}
	switch {
	case idle >= ExpireAfter:
		if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
			return t.DeleteChatSession(ctx, session.Address, session.JobID)
		}); err != nil {
			return err
		}
		message := session.DocumentName + " 超过 30 分钟没有回复，已留在网页待审核。"
		if len(session.QueuedJobIDs) > 0 {
			message += fmt.Sprintf("\n后面还排着 %d 份，想接着处理就回复「继续」。", len(session.QueuedJobIDs))
		} else {
			message += "\n想接着处理就回复「继续」。"
		}
		s.send(ctx, session, message)
	case !session.Reminded:
		if err := s.tx.WithinReadCommittedTransaction(ctx, func(t ports.Transaction) error {
			return t.MarkChatSessionReminded(ctx, session.Address, session.JobID, now)
		}); err != nil {
			return err
		}
		s.send(ctx, session, session.DocumentName+" 还没确认，10 分钟后将放回网页待审核。")
	}
	return nil
}

func (s Service) send(ctx context.Context, session ports.ChatSession, text string) {
	if err := s.notifier.Send(ctx, session.TenantID, session.Address, text); err != nil {
		s.logger.Warn("chat notify failed", "platform", session.Address.Platform, "error", err)
	}
}

// blockedReply 说明这份单据为什么还不能保存，以及怎么补。
func blockedReply(review ports.ReviewSnapshot) string {
	issues := blockingIssues(review)
	if len(issues) == 0 {
		return "这份单据还有问题没解决，请到网页查看。"
	}
	return "还不能保存：\n" + strings.Join(issues, "\n") + "\n回复编号补上缺的字段，或回复「作废」丢弃。"
}

// summarize 是保存后的一句回执：类型、名字、金额，够人一眼对上就行。
func summarize(review ports.ReviewSnapshot, documentName string) string {
	title := documentTitle(review, "")
	if title == "" {
		return documentName + " 已入账。"
	}
	return title + "。"
}

// documentTitle 是一份单据在聊天里的称呼。截图的文件名是机器合成的串，连发几张
// 就对不上哪张是哪张；识别出来之后改用「支付 · 商户 · 金额」称呼它。
func documentTitle(review ports.ReviewSnapshot, fallback string) string {
	parts := []string{documentTypeLabel(review.DocumentType)}
	for _, path := range []string{"merchant", "seller_name", "destination"} {
		if text := fieldText(review, path); text != "" {
			parts = append(parts, text)
			break
		}
	}
	for _, field := range review.Fields {
		if field.ValueType == "money_minor" && field.Presence == "present" {
			parts = append(parts, formatFieldValue(field, review))
			break
		}
	}
	if len(parts) == 1 {
		return truncateTitle(fallback)
	}
	return truncateTitle(strings.Join(parts, " · "))
}

// 称呼要能一眼看完，也要装得进会话表的长度约束。
func truncateTitle(title string) string {
	runes := []rune(title)
	if len(runes) <= 120 {
		return title
	}
	return string(runes[:119]) + "…"
}

func ruleMessage(err error, fallback string) string {
	var rule *domain.RuleError
	if errors.As(err, &rule) && rule.Message != "" {
		return rule.Message
	}
	return fallback
}

func isAny(text string, options ...string) bool {
	for _, option := range options {
		if text == option {
			return true
		}
	}
	return false
}

func candidateByID(review ports.ReviewSnapshot, id string) ports.LinkCandidate {
	for _, candidate := range review.Candidates {
		if candidate.ID == id {
			return candidate
		}
	}
	return ports.LinkCandidate{}
}

// factAmount 是这份单据自己的金额，分配总额不能超过它。
func factAmount(review ports.ReviewSnapshot) int64 {
	for _, path := range []string{"amount_minor", "total_minor"} {
		for _, field := range review.Fields {
			if field.Path == path && field.Presence == "present" {
				var minor int64
				if jsonNumber(field.Value, &minor) {
					return minor
				}
			}
		}
	}
	return 0
}

func allocatedSoFar(current plan) int64 {
	var total int64
	for _, allocation := range current.Allocations {
		total += allocation.AllocatedMinor
	}
	return total
}

func min64(left, right int64) int64 {
	if left < right {
		return left
	}
	return right
}

// addressLocks 按聊天地址分片加锁。分片数固定，内存有界；不同的人偶尔落在同一片
// 只是多等一会儿。任何路径都只锁一个地址，不会互相等死。
type addressLocks struct {
	stripes [64]sync.Mutex
}

func newAddressLocks() *addressLocks { return &addressLocks{} }

// 分片只看平台与 userid，不看企业：存量绑定补齐企业的那一刻，同一个人的地址会从
// 「企业未知」变成具体企业，两种写法必须落在同一片上，否则推送与收消息会各锁各的。
func (l *addressLocks) lock(address domain.ChatAddress) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(address.Platform + "\x00" + address.ExternalUserID))
	stripe := &l.stripes[hash.Sum32()%uint32(len(l.stripes))]
	stripe.Lock()
	return stripe.Unlock
}
