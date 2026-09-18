package chatconnectors

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/cryptography"
	postgresqladapter "github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/postgresql"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/system"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/testsupport/postgresqltest"
)

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

// 假探测：按 secret 决定通过或拒绝，并记住收到的凭据以证明解密正确。
type fakeProbe struct{ seen []string }

func (p *fakeProbe) Probe(_ context.Context, _, appKey, appSecret string) error {
	p.seen = append(p.seen, appKey+"/"+appSecret)
	if appSecret == "bad-secret" {
		return ErrCredentialsRejected
	}
	return nil
}

// 假运行时：记录起停顺序。
type fakeRuntime struct{ events []string }

func (r *fakeRuntime) Start(connector domain.ChatConnector, _ string) {
	r.events = append(r.events, "start:"+connector.AppKey)
}
func (r *fakeRuntime) Stop(connectorID string) { r.events = append(r.events, "stop:"+connectorID) }

type fixture struct {
	service Service
	store   *postgresqladapter.Store
	probe   *fakeProbe
	runtime *fakeRuntime
	tenant  domain.TenantContext
	other   domain.TenantContext
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	store := postgresqltest.Open(t)
	now := time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC)
	owner := ports.BootstrapOwner{
		UserID: "00000000-0000-4000-8000-000000000101", TenantID: "00000000-0000-4000-8000-000000000102",
		Email: "owner@example.test", PasswordHash: "test-only", DisplayName: "Owner", TenantName: "Tenant",
		DefaultCurrency: domain.CurrencyCNY, Timezone: "UTC", CreatedAt: now,
	}
	if err := store.BootstrapOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	// 第二个工作区，用来验 AppKey 不能被两边各认一次。
	if _, err := store.DB().Exec(`INSERT INTO tenants (id, name, default_currency, timezone, created_at, updated_at) VALUES (?, '另一个', 'CNY', 'UTC', ?, ?)`,
		"00000000-0000-4000-8000-000000000202", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO memberships (tenant_id, user_id, role, status, created_at, updated_at) VALUES (?, ?, 'owner', 'active', ?, ?)`,
		"00000000-0000-4000-8000-000000000202", owner.UserID, now, now); err != nil {
		t.Fatal(err)
	}
	cipher, err := cryptography.NewSecretCipher(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	probe, runtime := &fakeProbe{}, &fakeRuntime{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return fixture{
		service: NewService(store, store, cipher, probe, runtime, system.IDGenerator{}, fixedClock{now: now.Add(time.Hour)}, logger),
		store:   store,
		probe:   probe, runtime: runtime,
		tenant: domain.TenantContext{TenantID: owner.TenantID, UserID: owner.UserID, Role: domain.RoleOwner},
		other:  domain.TenantContext{TenantID: "00000000-0000-4000-8000-000000000202", UserID: owner.UserID, Role: domain.RoleOwner},
	}
}

func creds(name, appKey, secret string) Credentials {
	return Credentials{DisplayName: name, AppKey: appKey, AppSecret: []byte(secret)}
}

func (f fixture) activeConnector(t *testing.T, tenant domain.TenantContext, name, appKey string) Public {
	t.Helper()
	ctx := context.Background()
	created, err := f.service.Create(ctx, tenant, domain.ChatPlatformDingTalk, creds(name, appKey, "good-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Detect(ctx, tenant, created.ID); err != nil {
		t.Fatal(err)
	}
	active, err := f.service.Activate(ctx, tenant, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	return active
}

// 新增 → 检测 → 启用是唯一路径；密文只在服务层解密，界面拿到的是「已设置」。
func TestConnectorLifecycleCreateDetectActivate(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)

	if _, err := f.service.Get(ctx, f.tenant, "00000000-0000-4000-8000-00000000beef"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("empty get = %v", err)
	}
	created, err := f.service.Create(ctx, f.tenant, domain.ChatPlatformDingTalk, creds(" 甲公司 ", "  app-key-1  ", "good-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.DisplayName != "甲公司" || created.AppKey != "app-key-1" || !created.HasSecret ||
		created.DetectionStatus != domain.ChatConnectorDetectionPending || created.Active {
		t.Fatalf("created = %#v", created)
	}
	// 没检测就启用：拒绝。
	if _, err := f.service.Activate(ctx, f.tenant, created.ID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("activate before detect = %v", err)
	}
	detected, err := f.service.Detect(ctx, f.tenant, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detected.DetectionStatus != domain.ChatConnectorDetectionPassed || detected.DetectionAt == nil {
		t.Fatalf("detected = %#v", detected)
	}
	// 探测拿到的是解密后的明文，证明加密往返正确。
	if len(f.probe.seen) != 1 || f.probe.seen[0] != "app-key-1/good-secret" {
		t.Fatalf("probe saw %v", f.probe.seen)
	}
	active, err := f.service.Activate(ctx, f.tenant, created.ID)
	if err != nil || !active.Active {
		t.Fatalf("activate = %#v / %v", active, err)
	}
	if got := f.runtime.events; len(got) == 0 || got[len(got)-1] != "start:app-key-1" {
		t.Fatalf("runtime events = %v", got)
	}
	// 新增时密钥不可留空。
	if _, err := f.service.Create(ctx, f.tenant, domain.ChatPlatformDingTalk, creds("", "app-key-2", "")); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("create without secret = %v", err)
	}
}

// 多家企业各用自己的钉钉：一个工作区可以同时接多个机器人，各自独立起停。
func TestOneWorkspaceCanRunSeveralRobots(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	first := f.activeConnector(t, f.tenant, "甲公司", "key-a")
	second := f.activeConnector(t, f.tenant, "乙公司", "key-b")

	listed, err := f.service.List(ctx, f.tenant, domain.ChatPlatformDingTalk)
	if err != nil {
		t.Fatal(err)
	}
	// 测试时钟是固定的，两条创建时间相同，顺序不作断言；只看两个都在、都在跑。
	seen := map[string]bool{}
	for _, item := range listed {
		seen[item.ID] = item.Active
	}
	if len(listed) != 2 || !seen[first.ID] || !seen[second.ID] {
		t.Fatalf("listed = %#v", listed)
	}
	// 停一个不影响另一个。
	f.runtime.events = nil
	if _, err := f.service.Deactivate(ctx, f.tenant, first.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.runtime.events) != 1 || f.runtime.events[0] != "stop:"+first.ID {
		t.Fatalf("runtime events = %v", f.runtime.events)
	}
	still, err := f.service.Get(ctx, f.tenant, second.ID)
	if err != nil || !still.Active {
		t.Fatalf("second robot = %#v / %v", still, err)
	}
	// 别的工作区看不到、也动不了这里的机器人。
	if _, err := f.service.Get(ctx, f.other, second.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other tenant get = %v", err)
	}
}

// 换凭据即重置：检测打回 pending、启用清零、正在跑的连接停掉。新密钥没验过
// 就不该有连接在用它。
func TestUpdatingCredentialsResetsDetectionAndStopsTheConnection(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	active := f.activeConnector(t, f.tenant, "甲公司", "k1")
	f.runtime.events = nil
	updated, err := f.service.Update(ctx, f.tenant, active.ID, creds("甲公司", "k1", "rotated-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if updated.Active || updated.DetectionStatus != domain.ChatConnectorDetectionPending || updated.Version != 2 {
		t.Fatalf("updated = %#v", updated)
	}
	if len(f.runtime.events) != 1 || f.runtime.events[0] != "stop:"+active.ID {
		t.Fatalf("runtime events = %v", f.runtime.events)
	}
}

// 应用所属的企业只学一次；换了 AppKey 等于换了应用，学到的企业随之清掉。
func TestLearnedOrganizationIsKeptUntilTheAppChanges(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	active := f.activeConnector(t, f.tenant, "甲公司", "k1")
	if err := f.service.LearnCorp(ctx, active.ID, "k1", "ding-corp-a"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.LearnCorp(ctx, active.ID, "k1", "ding-corp-b"); err != nil {
		t.Fatal(err)
	}
	got, _ := f.service.Get(ctx, f.tenant, active.ID)
	if got.CorpID != "ding-corp-a" {
		t.Fatalf("corp = %q, want the first one kept", got.CorpID)
	}
	// 只改名字、同一个 AppKey：企业不变。
	renamed, err := f.service.Update(ctx, f.tenant, active.ID, creds("甲公司总部", "k1", ""))
	if err != nil || renamed.CorpID != "ding-corp-a" || renamed.DisplayName != "甲公司总部" {
		t.Fatalf("renamed = %#v / %v", renamed, err)
	}
	switched, err := f.service.Update(ctx, f.tenant, active.ID, creds("甲公司总部", "k2", ""))
	if err != nil || switched.CorpID != "" {
		t.Fatalf("switched app = %#v / %v", switched, err)
	}
}

// 检测失败要写回可展示的原因，且不能启用。
func TestFailedDetectionIsRecordedAndBlocksActivation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	created, err := f.service.Create(ctx, f.tenant, domain.ChatPlatformDingTalk, creds("", "k1", "bad-secret"))
	if err != nil {
		t.Fatal(err)
	}
	detected, err := f.service.Detect(ctx, f.tenant, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detected.DetectionStatus != domain.ChatConnectorDetectionFailed || detected.DetectionMessage != "钉钉拒绝了这对 AppKey/AppSecret" {
		t.Fatalf("detected = %#v", detected)
	}
	if _, err := f.service.Activate(ctx, f.tenant, created.ID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("activate after failure = %v", err)
	}
}

// 同一个 AppKey 不能被配置两次，无论在不在同一个工作区：机器人收到的消息必须能
// 唯一确定归属。报的是能看懂的规则错误，不是数据库原文。
func TestTheSameAppKeyCannotBeConfiguredTwice(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.service.Create(ctx, f.tenant, domain.ChatPlatformDingTalk, creds("", "shared-key", "s")); err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []domain.TenantContext{f.other, f.tenant} {
		_, err := f.service.Create(ctx, tenant, domain.ChatPlatformDingTalk, creds("", "shared-key", "s"))
		var rule *domain.RuleError
		if !errors.Is(err, domain.ErrConflict) || !errors.As(err, &rule) || rule.Code != "chat_connector_app_key_taken" {
			t.Fatalf("second claim of the same app key = %v", err)
		}
	}
}

// 启动时把已启用的连接全部拉起来；未启用的不动。某一个的密钥解不开时只跳过它、
// 标成检测失败并说明原因，其余照常启动——不能让一个坏凭据拖垮整个服务。
func TestStartActiveSkipsUnreadableConnectorsAndStartsTheRest(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	good := f.activeConnector(t, f.tenant, "甲公司", "k-active")
	broken := f.activeConnector(t, f.tenant, "乙公司", "k-broken")
	if _, err := f.service.Create(ctx, f.other, domain.ChatPlatformDingTalk, creds("", "k-idle", "good-secret")); err != nil {
		t.Fatal(err)
	}
	// 模拟主密钥换过：这一条的密文变成别的主密钥加密的东西。
	if _, err := f.store.DB().Exec(`UPDATE chat_connectors SET encrypted_app_secret = ? WHERE id = ?`,
		[]byte("not-a-valid-ciphertext-for-this-key"), broken.ID); err != nil {
		t.Fatal(err)
	}
	f.runtime.events = nil
	if err := f.service.StartActive(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.runtime.events) != 1 || f.runtime.events[0] != "start:k-active" {
		t.Fatalf("runtime events = %v", f.runtime.events)
	}
	after, err := f.service.Get(ctx, f.tenant, broken.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Active || after.DetectionStatus != domain.ChatConnectorDetectionFailed || after.DetectionMessage != undecryptableMessage {
		t.Fatalf("broken connector after start = %#v", after)
	}
	if still, _ := f.service.Get(ctx, f.tenant, good.ID); !still.Active {
		t.Fatalf("good connector was disturbed: %#v", still)
	}
}

// 只有能管集成配置的角色才能碰凭据。
func TestConnectorRequiresProviderManagementCapability(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	member := domain.TenantContext{TenantID: f.tenant.TenantID, UserID: f.tenant.UserID, Role: domain.RoleMember}
	if _, err := f.service.Create(ctx, member, domain.ChatPlatformDingTalk, creds("", "k", "s")); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("member create = %v", err)
	}
	if _, err := f.service.List(ctx, member, domain.ChatPlatformDingTalk); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("member list = %v", err)
	}
}

// 只改 AppKey 时密钥可以留空；删除把整条凭据连同密文一起移除。
func TestUpdateKeepsStoredSecretAndDeleteRemovesConnector(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	created, err := f.service.Create(ctx, f.tenant, domain.ChatPlatformDingTalk, creds("", "key-one", "secret-one"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Detect(ctx, f.tenant, created.ID); err != nil {
		t.Fatal(err)
	}
	// 留空保存：AppKey 换掉，密钥沿用，检测照例回到待检测。
	saved, err := f.service.Update(ctx, f.tenant, created.ID, creds("", "key-two", ""))
	if err != nil {
		t.Fatal(err)
	}
	if saved.AppKey != "key-two" || !saved.HasSecret || saved.DetectionStatus != domain.ChatConnectorDetectionPending {
		t.Fatalf("saved = %#v", saved)
	}
	// 沿用的确实是原来那把：探测拿到的明文仍是原密钥。
	if _, err := f.service.Detect(ctx, f.tenant, created.ID); err != nil {
		t.Fatal(err)
	}
	if last := f.probe.seen[len(f.probe.seen)-1]; last != "key-two/secret-one" {
		t.Fatalf("probe saw %q", last)
	}
	if _, err := f.service.Activate(ctx, f.tenant, created.ID); err != nil {
		t.Fatal(err)
	}

	if err := f.service.Delete(ctx, f.tenant, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Get(ctx, f.tenant, created.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("get after delete = %v", err)
	}
	var rows int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM chat_connectors WHERE tenant_id = ?`, f.tenant.TenantID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("ciphertext rows after delete = %d", rows)
	}
	if err := f.service.Delete(ctx, f.tenant, created.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

// 密文用当前主密钥解不开时（例如恢复到另一台机器），检测如实记为失败并说明原因，
// 启用给出能看懂的规则错误，而不是笼统的内部错误。
func TestUnreadableSecretIsReportedInsteadOfCrashing(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	created, err := f.service.Create(ctx, f.tenant, domain.ChatPlatformDingTalk, creds("", "k1", "good-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Detect(ctx, f.tenant, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE chat_connectors SET encrypted_app_secret = ? WHERE id = ?`,
		[]byte("not-a-valid-ciphertext-for-this-key"), created.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.service.Activate(ctx, f.tenant, created.ID)
	var rule *domain.RuleError
	if !errors.As(err, &rule) || rule.Code != "chat_connector_secret_unreadable" {
		t.Fatalf("activate with unreadable secret = %v", err)
	}
	detected, err := f.service.Detect(ctx, f.tenant, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detected.DetectionStatus != domain.ChatConnectorDetectionFailed || detected.DetectionMessage != undecryptableMessage {
		t.Fatalf("detect with unreadable secret = %#v", detected)
	}
}

// 已启用的机器人检测失败时一并停用，并如实记下原因——表约束要求启用的凭据必须
// 检测通过，以前这里会报 500，失败原因也记不下来。
func TestFailedDetectionOnAnActiveRobotDeactivatesIt(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	active := f.activeConnector(t, f.tenant, "甲公司", "k1")
	// 钉钉侧重置了密钥：换成一把探测会被拒绝的。
	cipher, _ := cryptography.NewSecretCipher(bytes.Repeat([]byte{0x42}, 32))
	rotated, err := cipher.Encrypt([]byte("bad-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE chat_connectors SET encrypted_app_secret = ? WHERE id = ?`, rotated, active.ID); err != nil {
		t.Fatal(err)
	}
	f.runtime.events = nil
	detected, err := f.service.Detect(ctx, f.tenant, active.ID)
	if err != nil {
		t.Fatalf("detect on an active robot = %v", err)
	}
	if detected.Active || detected.DetectionStatus != domain.ChatConnectorDetectionFailed ||
		detected.DetectionMessage != "钉钉拒绝了这对 AppKey/AppSecret" {
		t.Fatalf("detected = %#v", detected)
	}
	if len(f.runtime.events) != 1 || f.runtime.events[0] != "stop:"+active.ID {
		t.Fatalf("runtime events = %v, want the connection stopped", f.runtime.events)
	}
}

// 存量绑定只由迁移前那个机器人补齐企业：它学到企业时一次性补上本工作区的存量绑定。
// 同一工作区后来接入的别家企业机器人学到企业，不碰存量绑定——否则那家企业里同名
// userid 的人就能冒领。
func TestOnlyThePreMigrationRobotAdoptsLegacyBindings(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	legacy := f.activeConnector(t, f.tenant, "迁移前的机器人", "k-legacy")
	later := f.activeConnector(t, f.tenant, "后来接入的机器人", "k-later")
	if _, err := f.store.DB().Exec(`UPDATE chat_connectors SET adopts_legacy_identities = TRUE WHERE id = ?`, legacy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO chat_identities
		(platform, corp_id, external_user_id, tenant_id, user_id, created_by_user_id, created_at)
		VALUES ('dingtalk', '', 'u1', ?, ?, ?, now())`, f.tenant.TenantID, f.tenant.UserID, f.tenant.UserID); err != nil {
		t.Fatal(err)
	}
	corpOf := func() string {
		var corp string
		if err := f.store.DB().QueryRow(`SELECT corp_id FROM chat_identities WHERE external_user_id = 'u1'`).Scan(&corp); err != nil {
			t.Fatal(err)
		}
		return corp
	}
	// 后来接入的机器人先收到消息：学到自己的企业，存量绑定不动。
	if err := f.service.LearnCorp(ctx, later.ID, "k-later", "ding-corp-y"); err != nil {
		t.Fatal(err)
	}
	if got := corpOf(); got != "" {
		t.Fatalf("a later robot adopted the legacy binding into %q", got)
	}
	// 换过 AppKey 的迟到回调写不进去。
	if err := f.service.LearnCorp(ctx, legacy.ID, "k-some-old-app", "ding-corp-z"); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.service.Get(ctx, f.tenant, legacy.ID); got.CorpID != "" {
		t.Fatalf("a stale callback taught the robot %q", got.CorpID)
	}
	// 迁移前的机器人学到企业：存量绑定一次性补齐，标记随之撤销。
	if err := f.service.LearnCorp(ctx, legacy.ID, "k-legacy", "ding-corp-x"); err != nil {
		t.Fatal(err)
	}
	if got := corpOf(); got != "ding-corp-x" {
		t.Fatalf("legacy binding corp = %q, want the pre-migration robot's", got)
	}
	var adopts bool
	if err := f.store.DB().QueryRow(`SELECT adopts_legacy_identities FROM chat_connectors WHERE id = ?`, legacy.ID).Scan(&adopts); err != nil {
		t.Fatal(err)
	}
	if adopts {
		t.Fatal("legacy marker survived adoption")
	}
}
