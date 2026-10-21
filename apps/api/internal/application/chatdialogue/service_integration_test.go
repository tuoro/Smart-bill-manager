package chatdialogue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/cryptography"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/localstorage"
	postgresqladapter "github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/postgresql"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/system"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/documents"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/insights"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/processing"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/reviews"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/testsupport/postgresqltest"
)

type movingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *movingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *movingClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type recordingNotifier struct {
	mu   sync.Mutex
	sent []string
	// failing 为真时模拟推送失败（网络抖动、令牌过期）。
	failing bool
}

func (n *recordingNotifier) Send(_ context.Context, _ string, _ domain.ChatAddress, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failing {
		return errors.New("synthetic push failure")
	}
	n.sent = append(n.sent, text)
	return nil
}

func (n *recordingNotifier) setFailing(failing bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.failing = failing
}

func (n *recordingNotifier) last() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.sent) == 0 {
		return ""
	}
	return n.sent[len(n.sent)-1]
}

// 合成抽取器：不联网，交出测试当前编排的那份识别结果。
type scriptedExtractor struct {
	next *domain.BillVisibleTextEnvelope
	// failure 非空时模型调用失败，用来走识别失败的回执。
	failure **ports.ProviderCallError
}

func (scriptedExtractor) ProviderSchemaIdentity() ports.ProviderSchemaIdentity {
	return ports.ProviderSchemaIdentity{Version: "bill-visible-text-provider/2", SHA256: strings.Repeat("c", 64)}
}

func (e scriptedExtractor) Prepare(_ ports.ProviderCredentials, pages []ports.PageImage) (ports.PreparedBillExtraction, error) {
	if len(pages) != 1 {
		return nil, errors.New("expected one normalized page")
	}
	prepared := scriptedPrepared{envelope: *e.next}
	if e.failure != nil {
		prepared.failure = *e.failure
	}
	return prepared, nil
}

type scriptedPrepared struct {
	envelope domain.BillVisibleTextEnvelope
	failure  *ports.ProviderCallError
}

func (scriptedPrepared) RequestHash() string { return strings.Repeat("a", 64) }

func (scriptedPrepared) ProviderSchemaIdentity() ports.ProviderSchemaIdentity {
	return ports.ProviderSchemaIdentity{Version: "bill-visible-text-provider/2", SHA256: strings.Repeat("c", 64)}
}

func (p scriptedPrepared) Execute(context.Context) (ports.BillExtractionResult, error) {
	if p.failure != nil {
		return ports.BillExtractionResult{}, p.failure
	}
	return ports.BillExtractionResult{Envelope: p.envelope, ResponseHash: strings.Repeat("d", 64)}, nil
}

func paymentEnvelope(amount, merchant string) domain.BillVisibleTextEnvelope {
	return domain.BillVisibleTextEnvelope{
		SchemaVersion: "bill-visible-text/2",
		DocumentType:  string(domain.DocumentPayment),
		Payment: json.RawMessage(`{"amount":{"text":"CNY ` + amount + `","page":1},"currency":{"text":"CNY","page":1},` +
			`"merchant":{"text":"` + merchant + `","page":1},"transaction_time":{"text":"2026-09-12 20:29","page":1},` +
			`"timezone":{"text":"Asia/Shanghai","page":1},"payment_method":null,"order_number":null,"category":null}`),
		Invoice: json.RawMessage(`null`),
	}
}

func invoiceEnvelope(amount, seller, number string) domain.BillVisibleTextEnvelope {
	return domain.BillVisibleTextEnvelope{
		SchemaVersion: "bill-visible-text/2",
		DocumentType:  string(domain.DocumentInvoice),
		Payment:       json.RawMessage(`null`),
		Invoice: json.RawMessage(`{"invoice_number":{"text":"` + number + `","page":1},` +
			`"invoice_date":{"text":"2026-09-12","page":1},"amount_without_tax":null,"tax_amount":null,` +
			`"amount_with_tax":{"text":"` + amount + `","page":1},"currency":{"text":"CNY","page":1},` +
			`"seller_name":{"text":"` + seller + `","page":1},"buyer_name":{"text":"合成买方","page":1},"items":[]}`),
	}
}

type fixture struct {
	store    *postgresqladapter.Store
	intake   chatintake.Service
	reviews  reviews.Service
	dialogue Service
	address  domain.ChatAddress
	failure  **ports.ProviderCallError
	worker   *processing.Worker
	notifier *recordingNotifier
	clock    *movingClock
	tenant   domain.TenantContext
	staffID  string
	envelope *domain.BillVisibleTextEnvelope
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	store := postgresqltest.Open(t)
	ids := system.IDGenerator{}
	clock := &movingClock{now: time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)}
	owner := ports.BootstrapOwner{
		UserID: "00000000-0000-4000-8000-000000000101", TenantID: "00000000-0000-4000-8000-000000000102",
		Email: "owner@example.test", PasswordHash: "test-only", DisplayName: "Owner", TenantName: "Tenant",
		DefaultCurrency: domain.CurrencyCNY, Timezone: "Asia/Shanghai", CreatedAt: clock.Now(),
	}
	if err := store.BootstrapOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	cipher, err := cryptography.NewSecretCipher(bytes.Repeat([]byte{0x43}, 32))
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Encrypt([]byte("test-key"))
	if err != nil {
		t.Fatal(err)
	}
	identity := ports.ProviderSchemaIdentity{Version: "bill-visible-text-provider/2", SHA256: strings.Repeat("c", 64)}
	providerID := "00000000-0000-4000-8000-000000000103"
	if err := store.WithinTransaction(ctx, func(tx ports.Transaction) error {
		if err := tx.InsertProviderConfig(ctx, ports.ProviderConfig{
			ID: providerID, TenantID: owner.TenantID, BaseURL: "https://provider.example/v1",
			EncryptedAPIKey: encrypted, Model: "test-model", OutputMode: ports.ProviderOutputModeJSONSchema, TemperatureMode: ports.ProviderTemperatureZero, ThinkingMode: ports.ProviderThinkingProviderDefault,
			CapabilityStatus: "passed", CapabilitySafeMessage: "passed",
			CapabilitySchemaVersion: identity.Version, CapabilitySchemaSHA256: identity.SHA256,
			Version: 1, SafeFingerprint: "test-fingerprint", CreatedByUserID: owner.UserID,
			CreatedAt: clock.Now(), UpdatedAt: clock.Now(),
		}); err != nil {
			return err
		}
		return tx.ActivateProviderConfig(ctx, owner.TenantID, providerID, 1, identity, clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	objects, err := localstorage.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inspector, err := localstorage.NewInspector(objects, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	normalizer, err := localstorage.NewNormalizer(objects, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	uploads := documents.NewUploadService(objects, inspector, store, ids, clock)
	intake := chatintake.NewService(store, uploads, cryptography.TokenGenerator{}, ids, clock)
	envelope := paymentEnvelope("61.46", "美团")
	var failure *ports.ProviderCallError
	worker, err := processing.NewWorker(store, store, cipher, normalizer, objects, scriptedExtractor{next: &envelope, failure: &failure},
		store, ids, clock, logger, processing.WorkerConfig{
			Concurrency: 1, JobTimeout: 150 * time.Second, LeaseDuration: 165 * time.Second,
			PollInterval: 100 * time.Millisecond,
		})
	if err != nil {
		t.Fatal(err)
	}
	notifier := &recordingNotifier{}
	deletions := documents.NewDeletionService(store, objects, store, ids, clock)
	reviewService := reviews.NewService(store, store, ids, clock).WithDiscard(deletions)
	dialogue := NewService(store, store, reviewService, intake, notifier, clock, logger).
		WithQueries(insights.NewService(store), documents.NewQueryService(store, store, objects))
	worker.OnJobFinished(dialogue.Announce)

	tenant := domain.TenantContext{TenantID: owner.TenantID, UserID: owner.UserID, Role: domain.RoleOwner}
	issued, err := intake.IssueBindingCode(ctx, tenant, domain.ChatPlatformDingTalk)
	if err != nil {
		t.Fatal(err)
	}
	staffID := "staff-1"
	// 带企业的完整地址：多企业接入后认人靠「企业 + userid」。
	address := domain.ChatAddress{Platform: domain.ChatPlatformDingTalk, CorpID: "ding-corp-test", ExternalUserID: staffID}
	if _, err := intake.RedeemBindingCode(ctx, address, issued.Code, owner.TenantID); err != nil {
		t.Fatal(err)
	}
	return fixture{store: store, intake: intake, reviews: reviewService, dialogue: dialogue, address: address,
		failure: &failure, worker: worker, notifier: notifier, clock: clock, tenant: tenant, staffID: staffID, envelope: &envelope}
}

// deliver 走完整条路：钉钉投件 → 真实 Worker 识别 → 回执推送。
// seed 决定图案，variant 只动一个像素——同 seed 不同 variant 就是"视觉近似但字节
// 不同"，正是重复检测要认的那种。
func (f fixture) deliver(t *testing.T, name string, seed, variant int) {
	t.Helper()
	f.deliverAs(t, f.address, name, seed, variant)
}

// deliverAs 以指定的聊天账号投件并跑完识别。
func (f fixture) deliverAs(t *testing.T, from domain.ChatAddress, name string, seed, variant int) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.intake.Receive(ctx, chatintake.Message{
		Platform: from.Platform, CorpID: from.CorpID, ExternalUserID: from.ExternalUserID,
		FileName: name, MIME: "image/png", Source: bytes.NewReader(patternPNG(t, seed, variant)),
		TenantID: f.tenant.TenantID,
	}); err != nil {
		t.Fatal(err)
	}
	now := f.clock.Now()
	job, err := f.store.LeaseNextJob(ctx, "chat-test", now, now.Add(165*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.worker.ProcessOne(ctx, job); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) session(t *testing.T) (ports.ChatSession, bool) {
	t.Helper()
	session, err := f.store.FindChatSession(context.Background(), f.address)
	if errors.Is(err, domain.ErrNotFound) {
		return ports.ChatSession{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return session, true
}

func (f fixture) facts(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM payments WHERE deleted_at IS NULL`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func patternPNG(t *testing.T, seed, variant int) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			level := uint8((x*7 + y*seed*13) % 200)
			canvas.SetRGBA(x, y, color.RGBA{R: level, G: level, B: level, A: 255})
		}
	}
	if variant > 0 {
		// 只改一个像素的蓝色分量：字节变了，亮度几乎没动，视觉指纹仍然判为近似。
		canvas.SetRGBA(0, 0, color.RGBA{R: 0, G: 0, B: uint8(variant), A: 255})
	}
	var content bytes.Buffer
	if err := png.Encode(&content, canvas); err != nil {
		t.Fatal(err)
	}
	return content.Bytes()
}

// 识别完推回执，回「确认」即入账——与网页上按确认走的是同一条用例。
func TestReceiptThenConfirmCreatesFactAndClosesSession(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "meituan.png", 1, 0)

	card := f.notifier.last()
	for _, want := range []string{"支付 · 美团 · CNY 61.46 识别结果（支付）", "1. 商户  美团", "CNY 61.46", "2026-09-12 20:29", "回复「确认」保存"} {
		if !strings.Contains(card, want) {
			t.Fatalf("card missing %q:\n%s", want, card)
		}
	}
	session, ok := f.session(t)
	if !ok || session.State != StateAwaitingDecision || session.JobID == "" {
		t.Fatalf("session = %#v, ok=%v", session, ok)
	}
	if f.facts(t) != 0 {
		t.Fatal("receipt must not create a fact on its own")
	}

	reply := f.dialogue.Handle(ctx, f.address, "确认", f.tenant.TenantID)
	if !strings.HasPrefix(reply, "已保存。") || !strings.Contains(reply, "美团") {
		t.Fatalf("confirm reply = %q", reply)
	}
	if f.facts(t) != 1 {
		t.Fatalf("payments after confirm = %d", f.facts(t))
	}
	if _, ok := f.session(t); ok {
		t.Fatal("session survived confirmation")
	}
	// 会话结束后再说「确认」只会得到提示，不会重复入账。
	if got := f.dialogue.Handle(ctx, f.address, "确认", f.tenant.TenantID); !strings.HasPrefix(got, replyNoSession) {
		t.Fatalf("post-confirm reply = %q", got)
	}
	if f.facts(t) != 1 {
		t.Fatal("second confirm created another fact")
	}
}

// 作废等同网页驳回：不生成记录，会话结束，原件一并清掉——同一份文件因此可以
// 重新投递，不会被"这份文件之前已收过"永远挡在门外。
func TestDiscardRejectsAndRemovesOriginalSoTheFileCanComeBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "discard.png", 2, 0)
	if got := f.dialogue.Handle(ctx, f.address, "作废", f.tenant.TenantID); got != replyDiscarded {
		t.Fatalf("discard reply = %q", got)
	}
	if f.facts(t) != 0 {
		t.Fatal("discard created a fact")
	}
	if _, ok := f.session(t); ok {
		t.Fatal("session survived discard")
	}
	var documents int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM documents`).Scan(&documents); err != nil {
		t.Fatal(err)
	}
	if documents != 0 {
		t.Fatalf("documents after discard = %d, want the original gone", documents)
	}
	// 同样的字节可以再投一次，并且重新走到等待确认。
	f.deliver(t, "discard.png", 2, 0)
	session, ok := f.session(t)
	if !ok || session.State != StateAwaitingDecision {
		t.Fatalf("resend after discard = %#v, ok=%v", session, ok)
	}
}

// 看不懂的回复不做任何决定，只把可选项再说一遍。
func TestUnparsedReplyChangesNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "unparsed.png", 3, 0)
	if got := f.dialogue.Handle(ctx, f.address, "随便说点什么", f.tenant.TenantID); got != replyUnparsed {
		t.Fatalf("unparsed reply = %q", got)
	}
	if _, ok := f.session(t); !ok {
		t.Fatal("unparsed reply ended the session")
	}
	if f.facts(t) != 0 {
		t.Fatal("unparsed reply created a fact")
	}
}

// 20 分钟提醒一次，30 分钟收尾；单据始终留在网页待审核队列，超时不做业务决定。
func TestSweepRemindsOnceThenExpires(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "slow.png", 6, 0)
	before := len(f.notifier.sent)

	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.sent) != before {
		t.Fatal("swept too early")
	}

	f.clock.advance(RemindAfter + time.Minute)
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.notifier.last(), "支付 · 美团 · CNY 61.46 还没确认") {
		t.Fatalf("reminder = %q", f.notifier.last())
	}
	reminded := len(f.notifier.sent)
	// 只提醒这一次。
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.sent) != reminded {
		t.Fatalf("reminded twice: %#v", f.notifier.sent)
	}

	f.clock.advance(ExpireAfter - RemindAfter)
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.notifier.last(), "已留在网页待审核") || !strings.Contains(f.notifier.last(), "回复「继续」") {
		t.Fatalf("expiry = %q", f.notifier.last())
	}
	if _, ok := f.session(t); ok {
		t.Fatal("session survived expiry")
	}
	var status string
	if err := f.store.DB().QueryRow(`SELECT status FROM processing_jobs ORDER BY created_at DESC LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.JobNeedsReview) {
		t.Fatalf("job status after expiry = %q, want needs_review", status)
	}
}

func (f fixture) say(t *testing.T, text string) string {
	t.Helper()
	return f.dialogue.Handle(context.Background(), f.address, text, f.tenant.TenantID)
}

func (f fixture) paymentAmount(t *testing.T) int64 {
	t.Helper()
	var amount int64
	if err := f.store.DB().QueryRow(`SELECT amount_minor FROM payments WHERE deleted_at IS NULL ORDER BY created_at DESC LIMIT 1`).Scan(&amount); err != nil {
		t.Fatal(err)
	}
	return amount
}

// 回编号改字段：改完回到同一张卡（编号不变），再等确认。金额与时间都有固定写法，
// 写错当场说清该怎么写，不猜也不四舍五入。
func TestEditFieldByNumberThenConfirm(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "edit.png", 11, 0)

	if got := f.say(t, "3"); !strings.Contains(got, "把「金额」改成什么？") || !strings.Contains(got, "CNY 61.46") {
		t.Fatalf("amount prompt = %q", got)
	}
	if got := f.say(t, "不是数字"); !strings.Contains(got, "12.34") {
		t.Fatalf("bad amount reply = %q", got)
	}
	card := f.say(t, "99.90")
	if !strings.HasPrefix(card, "金额 → CNY 99.90。") || !strings.Contains(card, "3. 金额  CNY 99.90") {
		t.Fatalf("card after amount edit = %q", card)
	}

	if got := f.say(t, "4"); !strings.Contains(got, "年-月-日 时:分") {
		t.Fatalf("time prompt = %q", got)
	}
	if got := f.say(t, "9/10"); !strings.Contains(got, "2026-09-10 12:30") {
		t.Fatalf("bad time reply = %q", got)
	}
	card = f.say(t, "2026-09-10 12:30")
	if !strings.Contains(card, "4. 时间  2026-09-10 12:30") {
		t.Fatalf("card after time edit = %q", card)
	}

	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm = %q", got)
	}
	if got := f.paymentAmount(t); got != 9990 {
		t.Fatalf("stored amount = %d, want 9990", got)
	}
	var businessDate string
	if err := f.store.DB().QueryRow(`SELECT business_date::text FROM payments WHERE deleted_at IS NULL`).Scan(&businessDate); err != nil {
		t.Fatal(err)
	}
	if businessDate != "2026-09-10" {
		t.Fatalf("business date = %q, want the edited day", businessDate)
	}
}

// 疑似重复逐笔判断：判为独立记录后才能确认；判为同一笔就等于作废。
func TestResolveDuplicateThenConfirm(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "first.png", 21, 0)
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("first confirm = %q", got)
	}
	// 同一图案、只差一个像素：字节不同，视觉判为近似。
	// 同一张票重投会同时触发两类候选：近似文件与字段组合，逐笔判断。
	f.deliver(t, "again.png", 21, 7)
	card := f.notifier.last()
	if !strings.Contains(card, "笔疑似重复") || !strings.Contains(card, "回复「处理」") {
		t.Fatalf("duplicate card = %q", card)
	}
	if got := f.say(t, "确认"); got != replyNeedsResolve {
		t.Fatalf("confirm before resolving = %q", got)
	}
	if got := f.say(t, "处理"); !strings.Contains(got, "这是同一笔吗？") {
		t.Fatalf("duplicate question = %q", got)
	}
	if got := f.say(t, "说不清"); !strings.Contains(got, "同一笔") {
		t.Fatalf("unparsed duplicate answer = %q", got)
	}
	card = f.say(t, "不是")
	for strings.Contains(card, "这是同一笔吗？") {
		card = f.say(t, "不是")
	}
	if !strings.Contains(card, "疑似重复为独立记录") || !strings.Contains(card, "回复「确认」保存") {
		t.Fatalf("card after duplicates = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("second confirm = %q", got)
	}
	var payments int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM payments WHERE deleted_at IS NULL`).Scan(&payments); err != nil {
		t.Fatal(err)
	}
	if payments != 2 {
		t.Fatalf("payments = %d, want both kept", payments)
	}
}

func TestDuplicateJudgedSameDiscardsTheDocument(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "first.png", 22, 0)
	f.say(t, "确认")
	f.deliver(t, "again.png", 22, 9)
	if got := f.say(t, "处理"); !strings.Contains(got, "这是同一笔吗？") {
		t.Fatalf("duplicate question = %q", got)
	}
	if got := f.say(t, "同一笔"); got != replyDiscarded {
		t.Fatalf("same-payment answer = %q", got)
	}
	var payments int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM payments WHERE deleted_at IS NULL`).Scan(&payments); err != nil {
		t.Fatal(err)
	}
	if payments != 1 {
		t.Fatalf("payments = %d, want the duplicate discarded", payments)
	}
	if _, ok := f.session(t); ok {
		t.Fatal("session survived discard")
	}
}

// 关联候选：挑一张时自动按可分配额度关联，不再多问一句。
func TestLinkSingleCandidateInChat(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "payment.png", 31, 0)
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("payment confirm = %q", got)
	}
	*f.envelope = invoiceEnvelope("61.46", "美团", "INV-0001")
	f.deliver(t, "invoice.png", 32, 0)
	card := f.notifier.last()
	if !strings.Contains(card, "找到 1 张可关联的单据") {
		t.Fatalf("invoice card = %q", card)
	}
	choices := f.say(t, "处理")
	if !strings.Contains(choices, "可关联的单据：") || !strings.Contains(choices, "1. ") {
		t.Fatalf("candidate list = %q", choices)
	}
	card = f.say(t, "1")
	if !strings.HasPrefix(card, "已关联 ") || !strings.Contains(card, "CNY 61.46") {
		t.Fatalf("card after linking = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("invoice confirm = %q", got)
	}
	var links int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM payment_invoice_links WHERE ended_at IS NULL`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if links != 1 {
		t.Fatalf("allocation links = %d, want 1", links)
	}
}

// 明确「不关联」也是一种决定：记下来，确认时按"拒绝全部候选"提交。
func TestRejectAllCandidatesInChat(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "payment.png", 41, 0)
	f.say(t, "确认")
	*f.envelope = invoiceEnvelope("61.46", "美团", "INV-0002")
	f.deliver(t, "invoice.png", 42, 0)
	f.say(t, "处理")
	card := f.say(t, "不关联")
	if !strings.Contains(card, "· 不关联任何单据") {
		t.Fatalf("card after rejecting = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm = %q", got)
	}
	var links int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM payment_invoice_links WHERE ended_at IS NULL`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if links != 0 {
		t.Fatalf("allocation links = %d, want none", links)
	}
}

// 菜单按当前状态给出能做的事；漏票与待审核是聊天里唯二的查询，口径来自同一套用例。
func TestMenuAndQueries(t *testing.T) {
	f := newFixture(t)

	// 还没有单据时：只给通用选项，并提示菜单的存在。
	if got := f.say(t, "菜单"); !strings.Contains(got, "直接发支付截图或发票") ||
		strings.Contains(got, "当前在处理") {
		t.Fatalf("idle menu = %q", got)
	}
	if got := f.say(t, "随便说点什么"); !strings.Contains(got, "回复「菜单」") {
		t.Fatalf("idle hint = %q", got)
	}
	if got := f.say(t, "待审核"); got != "没有待审核的单据。" {
		t.Fatalf("idle pending = %q", got)
	}
	if got := f.say(t, "漏票"); got != "没有缺发票的支付，都齐了。" {
		t.Fatalf("idle gap = %q", got)
	}

	f.deliver(t, "menu.png", 51, 0)
	// 有单据时：先说这份单据怎么处理。
	menu := f.say(t, "菜单")
	if !strings.Contains(menu, "当前在处理：支付 · 美团 · CNY 61.46") || !strings.Contains(menu, "· 确认") ||
		!strings.Contains(menu, "· 编号") || !strings.Contains(menu, "· 漏票") {
		t.Fatalf("session menu = %q", menu)
	}
	if got := f.say(t, "待审核"); !strings.Contains(got, "还有 1 份待审核") || !strings.Contains(got, "menu.png") {
		t.Fatalf("pending with session = %q", got)
	}
	// 查询不动会话：问完还能接着确认。
	if session, ok := f.session(t); !ok || session.State != StateAwaitingDecision {
		t.Fatalf("session after queries = %#v", session)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm after queries = %q", got)
	}
	// 确认后这笔支付没有发票，漏票查询要认出它。
	gap := f.say(t, "漏票")
	if !strings.Contains(gap, "还缺发票的支付：") || !strings.Contains(gap, "美团") || !strings.Contains(gap, "CNY 61.46") {
		t.Fatalf("gap report = %q", gap)
	}
}

// 多张候选要逐张问金额：本单剩余与每张的可接额度都不能超，写错当场挡住。
func TestLinkMultipleCandidatesAsksEachAmount(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "payment-a.png", 61, 0)
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("first payment = %q", got)
	}
	*f.envelope = paymentEnvelope("20.00", "另一家店")
	f.deliver(t, "payment-b.png", 62, 0)
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("second payment = %q", got)
	}
	// 一张发票同时够得着两笔支付：两张候选。
	*f.envelope = invoiceEnvelope("81.46", "美团", "INV-MULTI")
	f.deliver(t, "invoice.png", 63, 0)
	if card := f.notifier.last(); !strings.Contains(card, "找到 2 张可关联的单据") {
		t.Fatalf("invoice card = %q", card)
	}
	if got := f.say(t, "处理"); !strings.Contains(got, "可关联的单据：") {
		t.Fatalf("candidate list = %q", got)
	}
	if got := f.say(t, "1,9"); !strings.Contains(got, "回复编号关联") {
		t.Fatalf("out-of-range choice = %q", got)
	}
	ask := f.say(t, "1,2")
	if !strings.Contains(ask, "分配多少？") || !strings.Contains(ask, "本单还剩 CNY 81.46") {
		t.Fatalf("first amount prompt = %q", ask)
	}
	if got := f.say(t, "很多"); !strings.Contains(got, "12.34") {
		t.Fatalf("bad amount = %q", got)
	}
	if got := f.say(t, "999.00"); !strings.Contains(got, "不超过") {
		t.Fatalf("over-limit amount = %q", got)
	}
	second := f.say(t, "61.46")
	if !strings.Contains(second, "已分配 CNY 61.46") || !strings.Contains(second, "本单还剩 CNY 20.00") {
		t.Fatalf("second amount prompt = %q", second)
	}
	card := f.say(t, "20.00")
	if !strings.Contains(card, "· 关联 ") || !strings.Contains(card, "CNY 61.46") || !strings.Contains(card, "CNY 20.00") {
		t.Fatalf("card after allocating = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm = %q", got)
	}
	var links int
	var allocated int64
	if err := f.store.DB().QueryRow(`SELECT count(*), coalesce(sum(allocated_minor), 0) FROM payment_invoice_links WHERE ended_at IS NULL`).Scan(&links, &allocated); err != nil {
		t.Fatal(err)
	}
	if links != 2 || allocated != 8146 {
		t.Fatalf("links = %d, allocated = %d, want 2 / 8146", links, allocated)
	}
}

// ── 本轮新增：排队、版本、退路、补字段、失败回执、继续、跨端、停用、分满 ──────

func paymentWithoutMerchant(amount string) domain.BillVisibleTextEnvelope {
	envelope := paymentEnvelope(amount, "x")
	envelope.Payment = json.RawMessage(`{"amount":{"text":"CNY ` + amount + `","page":1},"currency":{"text":"CNY","page":1},` +
		`"merchant":null,"transaction_time":{"text":"2026-09-12 20:29","page":1},` +
		`"timezone":{"text":"Asia/Shanghai","page":1},"payment_method":null,"order_number":null,"category":null}`)
	return envelope
}

// 对话进行中又识别完一份：排在后面并告诉用户，不抢占正在谈的这一份。当前这份
// 处理完，排着的那份直接接在回复里推出来。
func TestSecondDocumentQueuesBehindTheOneInProgress(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "first.png", 4, 0)
	first, _ := f.session(t)

	*f.envelope = paymentEnvelope("12.00", "瑞幸")
	f.deliver(t, "second.png", 5, 0)
	if note := f.notifier.last(); !strings.Contains(note, "支付 · 瑞幸 · CNY 12.00 识别完了，排在当前这份后面（排队 1 份）") {
		t.Fatalf("queue note = %q", note)
	}
	still, ok := f.session(t)
	if !ok || still.JobID != first.JobID || len(still.QueuedJobIDs) != 1 {
		t.Fatalf("session after second arrival = %#v", still)
	}

	// 用户对着第一份回「确认」，存下的就是第一份。回执与下一份的卡片合成一条主动
	// 推送（推送成功才建会话），同步回复为空。
	if reply := f.say(t, "确认"); reply != "" {
		t.Fatalf("confirm with queue replied %q, want the card pushed instead", reply)
	}
	pushed := f.notifier.last()
	if !strings.HasPrefix(pushed, "已保存。支付 · 美团 · CNY 61.46") || !strings.Contains(pushed, "下一份：") ||
		!strings.Contains(pushed, "支付 · 瑞幸 · CNY 12.00 识别结果") {
		t.Fatalf("confirm with queue pushed %q", pushed)
	}
	next, ok := f.session(t)
	if !ok || next.JobID == first.JobID || len(next.QueuedJobIDs) != 0 {
		t.Fatalf("session after advancing = %#v", next)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。支付 · 瑞幸") || strings.Contains(got, "下一份") {
		t.Fatalf("second confirm = %q", got)
	}
	if f.facts(t) != 2 {
		t.Fatalf("payments = %d, want both saved in order", f.facts(t))
	}
}

// 「确认」只作用于用户在聊天里看过的那一版。别人在网页上改了金额，聊天里的确认
// 不能把他没见过的值存成正式记录：先把新的一版摆给他重看。
func TestConfirmOnlyAppliesToTheVersionTheUserSaw(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "seen.png", 7, 0)
	session, _ := f.session(t)

	// 模拟网页上有人改了金额。
	current, err := f.reviews.Get(ctx, f.tenant, session.JobID)
	if err != nil {
		t.Fatal(err)
	}
	input := reviews.RevisionInput{ExpectedRevision: current.Revision, ExpectedOptimisticVersion: current.OptimisticVersion,
		DocumentType: current.DocumentType}
	for _, field := range current.Fields {
		if field.Path == "document_type" {
			continue
		}
		entry := reviews.RevisionFieldInput{Path: field.Path, ValueType: field.ValueType, Presence: field.Presence, Value: field.Value}
		for _, evidence := range field.Evidence {
			entry.EvidenceIDs = append(entry.EvidenceIDs, evidence.ID)
		}
		if field.Path == "amount_minor" {
			entry.Value = json.RawMessage(`8800`)
		}
		input.Fields = append(input.Fields, entry)
	}
	if _, err := f.reviews.Revise(ctx, f.tenant, session.JobID, input); err != nil {
		t.Fatal(err)
	}

	reply := f.say(t, "确认")
	if !strings.HasPrefix(reply, "这份单据刚在别处被修改过，请重新核对：") || !strings.Contains(reply, "CNY 88.00") {
		t.Fatalf("stale confirm = %q", reply)
	}
	if f.facts(t) != 0 {
		t.Fatal("a version the user never saw was saved")
	}
	// 看过新的一版之后再确认，才入账。
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm after re-reading = %q", got)
	}
	if got := f.paymentAmount(t); got != 8800 {
		t.Fatalf("stored amount = %d, want the version the user re-read", got)
	}
}

// 每一步都有退路：误回的「确认」不会被当成字段值写进去，「菜单」照常可用，
// 「取消」回到结果卡什么都不改。
func TestEveryStepHasAWayOut(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "exit.png", 8, 0)

	if got := f.say(t, "1"); !strings.Contains(got, "把「商户」改成什么？") || !strings.Contains(got, "不改就回复「取消」") {
		t.Fatalf("merchant prompt = %q", got)
	}
	if got := f.say(t, "确认"); !strings.Contains(got, "你正在填「商户」") {
		t.Fatalf("confirm while editing = %q", got)
	}
	if got := f.say(t, "菜单"); !strings.Contains(got, "· 取消") {
		t.Fatalf("menu while editing = %q", got)
	}
	card := f.say(t, "取消")
	if !strings.HasPrefix(card, "已取消，什么都没改。") || !strings.Contains(card, "1. 商户  美团") {
		t.Fatalf("cancel = %q", card)
	}
	if session, _ := f.session(t); session.State != StateAwaitingDecision {
		t.Fatalf("state after cancel = %s", session.State)
	}
	if got := f.say(t, "取消"); got != replyNothingToCancel {
		t.Fatalf("cancel with nothing to cancel = %q", got)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。支付 · 美团") {
		t.Fatalf("confirm = %q", got)
	}
	var merchant string
	if err := f.store.DB().QueryRow(`SELECT merchant FROM payments WHERE deleted_at IS NULL`).Scan(&merchant); err != nil {
		t.Fatal(err)
	}
	if merchant != "美团" {
		t.Fatalf("merchant = %q, a command word leaked into the record", merchant)
	}
}

// AI 没识别出来的字段在聊天里也能补：给值，再照着原件给出原文作证据（ADR-0041）。
// 被校验挡住的单据因此不必非回网页不可。
func TestFillAFieldTheAIMissedWithAQuoteFromTheOriginal(t *testing.T) {
	f := newFixture(t)
	*f.envelope = paymentWithoutMerchant("23.50")
	f.deliver(t, "no-merchant.png", 9, 0)

	card := f.notifier.last()
	if !strings.Contains(card, "还不能保存") || !strings.Contains(card, "1. 商户：") || !strings.Contains(card, "1. 商户  （未识别）") {
		t.Fatalf("blocked card = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "还不能保存：") {
		t.Fatalf("confirm while blocked = %q", got)
	}
	if got := f.say(t, "1"); !strings.Contains(got, "「商户」没有识别出来") || !strings.Contains(got, "票面上没有就回复「取消」") {
		t.Fatalf("missing field prompt = %q", got)
	}
	if got := f.say(t, "瑞幸咖啡"); !strings.Contains(got, "票面上这一项原文怎么写") {
		t.Fatalf("quote prompt = %q", got)
	}
	card = f.say(t, "同上")
	if !strings.HasPrefix(card, "商户 → 瑞幸咖啡（原件第 1 页：瑞幸咖啡）。") || !strings.Contains(card, "回复「确认」保存") {
		t.Fatalf("card after filling = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。支付 · 瑞幸咖啡 · CNY 23.50") {
		t.Fatalf("confirm after filling = %q", got)
	}
	var merchant string
	if err := f.store.DB().QueryRow(`SELECT merchant FROM payments WHERE deleted_at IS NULL`).Scan(&merchant); err != nil {
		t.Fatal(err)
	}
	if merchant != "瑞幸咖啡" {
		t.Fatalf("merchant = %q", merchant)
	}
}

// 识别失败要有一句准确的结局：说原因，指向网页上的「重试」，不叫人重发同一个
// 文件（同样的字节会被判为重复）。失败不开会话。
func TestFailedRecognitionTellsTheSenderWhereToRetry(t *testing.T) {
	f := newFixture(t)
	*f.failure = &ports.ProviderCallError{Code: "provider_timeout", SafeMessage: "模型响应超时", Retryable: false}
	f.deliver(t, "timeout.png", 10, 0)
	note := f.notifier.last()
	if !strings.Contains(note, "timeout.png 识别失败：模型响应超时") || !strings.Contains(note, "点「重试」") {
		t.Fatalf("failure note = %q", note)
	}
	if _, ok := f.session(t); ok {
		t.Fatal("a failed recognition opened a session")
	}
}

// 超时收走的单据能在聊天里回「继续」找回，不必跑去网页。
func TestContinueBringsBackWorkThatTimedOut(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "later.png", 12, 0)
	f.clock.advance(ExpireAfter + time.Minute)
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.session(t); ok {
		t.Fatal("session survived expiry")
	}
	if got := f.say(t, "确认"); !strings.Contains(got, "回复「继续」") {
		t.Fatalf("confirm with nothing open = %q", got)
	}
	if reply := f.say(t, "继续"); reply != "" {
		t.Fatalf("continue replied %q, want the card pushed", reply)
	}
	if card := f.notifier.last(); !strings.Contains(card, "支付 · 美团 · CNY 61.46 识别结果") {
		t.Fatalf("resumed card = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm after resuming = %q", got)
	}
	if got := f.say(t, "继续"); got != replyNothingToResume {
		t.Fatalf("continue with nothing left = %q", got)
	}
}

// 闲置按最后一次互动算：正在一问一答的人不会在第 30 分钟被收走。
func TestIdleTimeCountsFromTheLastInteraction(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "busy.png", 13, 0)
	f.clock.advance(25 * time.Minute)
	f.say(t, "3")
	f.clock.advance(10 * time.Minute)
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.session(t); !ok {
		t.Fatal("an active conversation was expired 35 minutes after the card, 10 minutes after the last reply")
	}
}

// 单据已经在网页上处理完：聊天里的下一句不再作用于它，会话收掉。
func TestDocumentHandledOnTheWebEndsTheChat(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "web.png", 14, 0)
	session, _ := f.session(t)
	current, err := f.reviews.Get(ctx, f.tenant, session.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reviews.Confirm(ctx, f.tenant, session.JobID, reviews.ConfirmInput{
		ExpectedRevision: current.Revision, DuplicateResolutions: []domain.DuplicateResolution{},
		Allocations: []domain.AllocationRequest{}, AssociationMode: reviews.AssociationNoCandidate,
		IdempotencyKey: "web-confirm-1", RequestID: "web-confirm-1",
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.say(t, "确认"); got != replyHandledElsewhere {
		t.Fatalf("chat after web confirm = %q", got)
	}
	if f.facts(t) != 1 {
		t.Fatalf("payments = %d, want exactly the web one", f.facts(t))
	}
	if _, ok := f.session(t); ok {
		t.Fatal("session survived the web decision")
	}
}

// 停用的成员在聊天里什么都做不了，哪怕他手上还有一份在谈。
func TestSuspendedMemberCannotActInChat(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const memberID = "00000000-0000-4000-8000-000000000301"
	now := f.clock.Now()
	if _, err := f.store.DB().Exec(`INSERT INTO users (id, email, password_hash, display_name, created_at, updated_at)
		VALUES (?, 'member@example.test', 'test-only', 'Member', ?, ?)`, memberID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO memberships (tenant_id, user_id, role, status, created_at, updated_at)
		VALUES (?, ?, 'member', 'active', ?, ?)`, f.tenant.TenantID, memberID, now, now); err != nil {
		t.Fatal(err)
	}
	member := domain.TenantContext{TenantID: f.tenant.TenantID, UserID: memberID, Role: domain.RoleMember}
	code, err := f.intake.IssueBindingCode(ctx, member, domain.ChatPlatformDingTalk)
	if err != nil {
		t.Fatal(err)
	}
	memberAddress := domain.ChatAddress{Platform: domain.ChatPlatformDingTalk, CorpID: "ding-corp-test", ExternalUserID: "staff-2"}
	if _, err := f.intake.RedeemBindingCode(ctx, memberAddress, code.Code, f.tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	f.deliverAs(t, memberAddress, "member.png", 15, 0)
	if _, err := f.store.DB().Exec(`UPDATE memberships SET status = 'suspended' WHERE user_id = ?`, memberID); err != nil {
		t.Fatal(err)
	}
	reply := f.dialogue.Handle(ctx, memberAddress, "确认", f.tenant.TenantID)
	if strings.HasPrefix(reply, "已保存") {
		t.Fatalf("suspended member confirmed a document: %q", reply)
	}
	if f.facts(t) != 0 {
		t.Fatal("a suspended member created a fact from chat")
	}
}

// 挑了两张候选，第一张就把本单分满：系统不替人决定第二张「那就不关联了」，
// 明说情况，由人回「够了」或「重选」。
func TestFullyAllocatedInvoiceAsksBeforeDroppingTheRest(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "payment-a.png", 71, 0)
	f.say(t, "确认")
	*f.envelope = paymentEnvelope("20.00", "另一家店")
	f.deliver(t, "payment-b.png", 72, 0)
	f.say(t, "确认")
	*f.envelope = invoiceEnvelope("61.46", "美团", "INV-FULL")
	f.deliver(t, "invoice.png", 73, 0)
	f.say(t, "处理")
	ask := f.say(t, "1,2")
	if !strings.Contains(ask, "分配多少？") {
		t.Fatalf("amount prompt = %q", ask)
	}
	full := f.say(t, "61.46")
	if !strings.Contains(full, "本单已经分满，挑中的其余 1 张不会关联") || !strings.Contains(full, "「够了」") {
		t.Fatalf("fully allocated = %q", full)
	}
	card := f.say(t, "够了")
	if !strings.Contains(card, "· 关联 ") || !strings.Contains(card, "回复「确认」保存") {
		t.Fatalf("card after enough = %q", card)
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, "已保存。") {
		t.Fatalf("confirm = %q", got)
	}
	var links int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM payment_invoice_links WHERE ended_at IS NULL`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if links != 1 {
		t.Fatalf("links = %d, want only the allocated one", links)
	}
}

// 排查表里写的三句绑定回复都要对得上：码无效、码属于别的工作区、账号已绑在别人名下。
func TestBindingRepliesMatchWhatTheTroubleshootingTableSays(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	stranger := domain.ChatAddress{Platform: domain.ChatPlatformDingTalk, CorpID: "ding-corp-test", ExternalUserID: "stranger"}
	if got := f.dialogue.Handle(ctx, stranger, "not-a-code", f.tenant.TenantID); got != replyInvalidCode {
		t.Fatalf("invalid code = %q", got)
	}
	if got := f.dialogue.Handle(ctx, stranger, "", f.tenant.TenantID); got != replyNotLinked {
		t.Fatalf("empty text from a stranger = %q", got)
	}
	// 本工作区发的码，拿到另一个工作区的机器人上兑换。
	code, err := f.intake.IssueBindingCode(ctx, f.tenant, domain.ChatPlatformDingTalk)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.dialogue.Handle(ctx, stranger, code.Code, "00000000-0000-4000-8000-00000000dead"); got != replyWrongTenant {
		t.Fatalf("code from another workspace = %q", got)
	}
	// 已绑定的人经由别的工作区的机器人说话：认得出来，但请他去用自己的那个。
	if got := f.dialogue.Handle(ctx, f.address, "菜单", "00000000-0000-4000-8000-00000000dead"); got != replyBoundElsewhere {
		t.Fatalf("bound member through another workspace = %q", got)
	}
}

// 先送达再建会话：结果卡没送到，就不能让下一句「确认」落在一份用户没见过的单据上。
// 没送到的单据回「继续」即可找回。
func TestUndeliveredCardOpensNoSessionAndContinueRecoversIt(t *testing.T) {
	f := newFixture(t)
	f.notifier.setFailing(true)
	f.deliver(t, "lost.png", 16, 0)
	f.notifier.setFailing(false)
	if _, ok := f.session(t); ok {
		t.Fatal("a session was opened for a card that never arrived")
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, replyNoSession) || f.facts(t) != 0 {
		t.Fatalf("confirm without a delivered card = %q", got)
	}
	f.say(t, "继续")
	if card := f.notifier.last(); !strings.Contains(card, "支付 · 美团 · CNY 61.46 识别结果") {
		t.Fatalf("continue = %q", card)
	}
}

// 「继续」一次把积下的都排上：最早的一份先推，其余排队，逐份推进。
func TestContinueQueuesEverythingThatWasWaiting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "a.png", 17, 0)
	// 测试时钟是固定的；隔开一分钟，「最早的一份」才有确定的先后。
	f.clock.advance(time.Minute)
	*f.envelope = paymentEnvelope("12.00", "瑞幸")
	f.deliver(t, "b.png", 18, 0)
	f.clock.advance(ExpireAfter + time.Minute)
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.notifier.last(), "后面还排着 1 份") {
		t.Fatalf("expiry with a queue = %q", f.notifier.last())
	}
	f.say(t, "继续")
	if card := f.notifier.last(); !strings.HasPrefix(card, "一共 2 份等你处理，先看最早的这份：") || !strings.Contains(card, "美团") {
		t.Fatalf("continue = %q", card)
	}
	if got := f.say(t, "继续"); !strings.Contains(got, "美团") {
		t.Fatalf("continue with a session open should re-show the card, got %q", got)
	}
	f.say(t, "确认")
	if got := f.notifier.last(); !strings.Contains(got, "下一份：") || !strings.Contains(got, "瑞幸") {
		t.Fatalf("advance after continue = %q", got)
	}
}

// 排着的那份如果已经在网页上处理掉，推进时跳过它，不推一张过期的卡。
func TestAdvanceSkipsQueuedWorkAlreadyHandledOnTheWeb(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "current.png", 19, 0)
	*f.envelope = paymentEnvelope("12.00", "瑞幸")
	f.deliver(t, "queued.png", 20, 0)
	session, _ := f.session(t)
	queued := session.QueuedJobIDs[0]
	review, err := f.reviews.Get(ctx, f.tenant, queued)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reviews.Confirm(ctx, f.tenant, queued, reviews.ConfirmInput{
		ExpectedRevision: review.Revision, DuplicateResolutions: []domain.DuplicateResolution{},
		Allocations: []domain.AllocationRequest{}, AssociationMode: reviews.AssociationNoCandidate,
		IdempotencyKey: "web-confirm-queued", RequestID: "web-confirm-queued",
	}); err != nil {
		t.Fatal(err)
	}
	got := f.say(t, "确认")
	if !strings.HasPrefix(got, "已保存。支付 · 美团") || strings.Contains(got, "下一份") {
		t.Fatalf("advance over handled work = %q", got)
	}
	if _, ok := f.session(t); ok {
		t.Fatal("a session was opened for work already handled on the web")
	}
}

// 补缺失字段时原文可以与值不同（票面写法往往不同于标准写法）；空原文被挡下。
func TestMissingFieldQuoteCanDifferFromTheValue(t *testing.T) {
	f := newFixture(t)
	*f.envelope = paymentWithoutMerchant("23.50")
	f.deliver(t, "quote.png", 23, 0)
	f.say(t, "1")
	f.say(t, "瑞幸咖啡")
	if got := f.say(t, "   "); !strings.Contains(got, "1 到 500 个字") {
		t.Fatalf("empty quote = %q", got)
	}
	card := f.say(t, "luckin coffee 瑞幸咖啡（国贸店）")
	if !strings.HasPrefix(card, "商户 → 瑞幸咖啡（原件第 1 页：luckin coffee 瑞幸咖啡（国贸店））。") {
		t.Fatalf("card after quoting = %q", card)
	}
}

// 挑错了候选可以「重选」，回到挑选这一步重新来。
func TestReselectCandidatesAfterAllocatingEverything(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "payment-a.png", 81, 0)
	f.say(t, "确认")
	*f.envelope = paymentEnvelope("20.00", "另一家店")
	f.deliver(t, "payment-b.png", 82, 0)
	f.say(t, "确认")
	*f.envelope = invoiceEnvelope("61.46", "美团", "INV-RESELECT")
	f.deliver(t, "invoice.png", 83, 0)
	f.say(t, "处理")
	f.say(t, "1,2")
	f.say(t, "61.46")
	if got := f.say(t, "说不清"); !strings.Contains(got, "「够了」") {
		t.Fatalf("unparsed while fully allocated = %q", got)
	}
	if got := f.say(t, "确认"); !strings.Contains(got, "你正在填分配金额") {
		t.Fatalf("confirm while allocating = %q", got)
	}
	if got := f.say(t, "重选"); !strings.Contains(got, "可关联的单据：") {
		t.Fatalf("reselect = %q", got)
	}
	card := f.say(t, "不关联")
	if !strings.Contains(card, "· 不关联任何单据") {
		t.Fatalf("card after reselecting = %q", card)
	}
}

// 判重复那一步误回「确认」只提示一句，不当成判断。
func TestConfirmWhileJudgingADuplicateOnlyReminds(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "first.png", 24, 0)
	f.say(t, "确认")
	f.deliver(t, "again.png", 24, 5)
	f.say(t, "处理")
	if got := f.say(t, "确认"); !strings.Contains(got, "你正在判断疑似重复") {
		t.Fatalf("confirm while judging = %q", got)
	}
	if session, _ := f.session(t); session.State != StateAwaitingDuplicate {
		t.Fatalf("state = %s, want still judging", session.State)
	}
}

// 推进到下一份时推送失败：回执仍经回复送达，不建会话，提示用「继续」找回——
// 下一句「确认」不会作用在一张用户没收到的卡片上。
func TestAdvanceDoesNotOpenTheNextCardWhenItCannotBeDelivered(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "first.png", 25, 0)
	*f.envelope = paymentEnvelope("12.00", "瑞幸")
	f.deliver(t, "second.png", 26, 0)
	f.notifier.setFailing(true)
	reply := f.say(t, "确认")
	f.notifier.setFailing(false)
	if !strings.HasPrefix(reply, "已保存。支付 · 美团") || !strings.Contains(reply, "回复「继续」") {
		t.Fatalf("confirm when the next card cannot be pushed = %q", reply)
	}
	if _, ok := f.session(t); ok {
		t.Fatal("a session was opened for a card that was never delivered")
	}
	if got := f.say(t, "确认"); !strings.HasPrefix(got, replyNoSession) || f.facts(t) != 1 {
		t.Fatalf("second confirm acted on an undelivered card: %q", got)
	}
}

// 多选候选后一笔都没分就「取消」或「够了」：不能留下一个确认时必被拒绝的计划。
func TestAbandoningAMultiCandidateChoiceLeavesNothingHalfDecided(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "payment-a.png", 91, 0)
	f.say(t, "确认")
	*f.envelope = paymentEnvelope("20.00", "另一家店")
	f.deliver(t, "payment-b.png", 92, 0)
	f.say(t, "确认")
	*f.envelope = invoiceEnvelope("61.46", "美团", "INV-ABANDON")
	f.deliver(t, "invoice.png", 93, 0)
	f.say(t, "处理")
	f.say(t, "1,2")
	if got := f.say(t, "够了"); !strings.Contains(got, "还没分配任何一张") {
		t.Fatalf("enough with nothing allocated = %q", got)
	}
	card := f.say(t, "取消")
	if !strings.Contains(card, "找到 2 张可关联的单据") || !strings.Contains(card, "回复「处理」") {
		t.Fatalf("card after abandoning = %q", card)
	}
	if got := f.say(t, "确认"); got != replyNeedsResolve {
		t.Fatalf("confirm after abandoning = %q", got)
	}
}

// 命令词不当成字段值：「继续」「处理」这类词写进商户名，就是一条与原件不符的记录。
func TestCommandWordsAreNeverTakenAsFieldValues(t *testing.T) {
	f := newFixture(t)
	f.deliver(t, "words.png", 27, 0)
	f.say(t, "1")
	for _, word := range []string{"继续", "处理", "保存"} {
		if got := f.say(t, word); !strings.Contains(got, "你正在填「商户」") {
			t.Fatalf("%s while editing = %q", word, got)
		}
	}
	card := f.say(t, "取消")
	if !strings.Contains(card, "1. 商户  美团") {
		t.Fatalf("merchant changed by a command word: %q", card)
	}
}

// 当前这份已在网页上处理掉：闲置扫描不再催它，排着的下一份照常推出来。
func TestSweepPushesTheQueueWhenTheCurrentDocumentWasHandledOnTheWeb(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver(t, "current.png", 28, 0)
	*f.envelope = paymentEnvelope("12.00", "瑞幸")
	f.deliver(t, "queued.png", 29, 0)
	session, _ := f.session(t)
	current, err := f.reviews.Get(ctx, f.tenant, session.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reviews.Confirm(ctx, f.tenant, session.JobID, reviews.ConfirmInput{
		ExpectedRevision: current.Revision, DuplicateResolutions: []domain.DuplicateResolution{},
		Allocations: []domain.AllocationRequest{}, AssociationMode: reviews.AssociationNoCandidate,
		IdempotencyKey: "web-confirm-current", RequestID: "web-confirm-current",
	}); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(RemindAfter + time.Minute)
	if err := f.dialogue.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	pushed := f.notifier.last()
	if !strings.Contains(pushed, "已在网页上处理完") || !strings.Contains(pushed, "瑞幸") {
		t.Fatalf("sweep after a web decision pushed %q", pushed)
	}
	next, ok := f.session(t)
	if !ok || next.JobID == session.JobID {
		t.Fatalf("session after sweep = %#v", next)
	}
}
