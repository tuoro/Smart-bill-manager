package emails

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/emailmime"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/localstorage"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/postgresql"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/system"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/documents"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/testsupport/postgresqltest"
)

const syntheticOnePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func TestEmailArchiveLifecyclePreservesSourceAndDocumentBoundaries(t *testing.T) {
	fixture := newEmailIntegrationFixture(t)
	source := fixture.registerSource(t, "email-source-lifecycle")
	if source.DisplayName != "合成财务邮箱" || source.MailboxAddress != "finance@example.invalid" ||
		source.IMAPHost != "imap.example.invalid" || source.Status != domain.EmailSourcePendingConnection {
		t.Fatalf("canonical source = %#v", source)
	}
	registrationReplay, err := fixture.service.Register(context.Background(), RegisterInput{
		Tenant: fixture.tenant, Registration: validEmailRegistration(),
		IdempotencyKey: "email-source-lifecycle", RequestID: "email-source-replay",
	})
	if err != nil || !registrationReplay.Replayed || registrationReplay.Source.ID != source.ID {
		t.Fatalf("source replay = %#v, error=%v", registrationReplay, err)
	}
	changed := validEmailRegistration()
	changed.DisplayName = "另一个名称"
	_, err = fixture.service.Register(context.Background(), RegisterInput{
		Tenant: fixture.tenant, Registration: changed,
		IdempotencyKey: "email-source-lifecycle", RequestID: "email-source-conflict",
	})
	var sourceConflict *domain.RuleError
	if !errors.As(err, &sourceConflict) || sourceConflict.Code != "idempotency_key_conflict" {
		t.Fatalf("source idempotency conflict = %v", err)
	}
	_, err = fixture.service.Register(context.Background(), RegisterInput{
		Tenant: fixture.tenant, Registration: validEmailRegistration(),
		IdempotencyKey: "email-source-duplicate", RequestID: "email-source-duplicate-request",
	})
	if !errors.As(err, &sourceConflict) || sourceConflict.Code != "email_source_exists" {
		t.Fatalf("source identity conflict = %v", err)
	}
	png, err := base64.StdEncoding.DecodeString(syntheticOnePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	raw := syntheticMixedEmail(png)
	receivedAt := fixture.now.Add(time.Hour)
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("a", 64), ReceivedAt: receivedAt,
		Raw: bytes.NewReader(raw), RequestID: "archive-lifecycle-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Replayed || result.Status != domain.EmailMessageArchived ||
		len(result.Attachments) != 4 || len(result.CreatedDocumentIDs) != 1 || len(result.CreatedJobIDs) != 1 {
		t.Fatalf("archive result = %#v", result)
	}
	queued := findAttachmentByName(t, result.Attachments, "invoice.png")
	unsupported := findAttachmentByName(t, result.Attachments, "notes.txt")
	empty := findAttachmentByName(t, result.Attachments, "empty.txt")
	forged := findAttachmentByName(t, result.Attachments, "forged.png")
	if queued.ProcessingStatus != domain.EmailAttachmentQueued || queued.DocumentID == "" || queued.JobID == "" {
		t.Fatalf("queued attachment = %#v", queued)
	}
	if unsupported.ProcessingStatus != domain.EmailAttachmentArchivedOnly || unsupported.SafeReasonCode != "unsupported_attachment_type" {
		t.Fatalf("unsupported attachment = %#v", unsupported)
	}
	if empty.ProcessingStatus != domain.EmailAttachmentArchivedOnly || empty.SafeReasonCode != "empty_attachment" {
		t.Fatalf("empty attachment = %#v", empty)
	}
	if forged.ProcessingStatus != domain.EmailAttachmentArchivedOnly || forged.SafeReasonCode != "document_signature_mismatch" {
		t.Fatalf("forged attachment = %#v", forged)
	}

	replayed, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("a", 64), ReceivedAt: receivedAt,
		Raw: bytes.NewReader(raw), RequestID: "archive-lifecycle-replay",
	})
	if err != nil || !replayed.Replayed || replayed.MessageID != result.MessageID {
		t.Fatalf("replay = %#v, error=%v", replayed, err)
	}
	_, err = fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("a", 64), ReceivedAt: receivedAt,
		Raw: bytes.NewReader(append(append([]byte(nil), raw...), '\n')), RequestID: "archive-lifecycle-conflict",
	})
	var conflict *domain.RuleError
	if !errors.As(err, &conflict) || conflict.Code != "email_message_identity_conflict" || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("identity conflict = %v", err)
	}

	second, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("b", 64), ReceivedAt: receivedAt.Add(time.Minute),
		Raw: bytes.NewReader(syntheticImageEmail("第二封合成邮件", png)), RequestID: "archive-lifecycle-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Attachments) != 1 || second.Attachments[0].ProcessingStatus != domain.EmailAttachmentExisting ||
		second.Attachments[0].DocumentID != queued.DocumentID || len(second.CreatedDocumentIDs) != 0 {
		t.Fatalf("exact duplicate attachment = %#v", second)
	}

	sources, err := fixture.service.ListSources(context.Background(), fixture.tenant)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources = %#v, error=%v", sources, err)
	}
	if sources[0].Status != domain.EmailSourceActive || sources[0].MessageCount != 2 ||
		sources[0].AttachmentCount != 5 || sources[0].BlockedCount != 0 || sources[0].LastArchivedAt == nil {
		t.Fatalf("source projection = %#v", sources[0])
	}
	jobs, err := fixture.store.ListJobs(context.Background(), fixture.tenant.TenantID, nil)
	if err != nil || len(jobs) != 1 || jobs[0].IngestionKind != domain.DocumentIngestionEmail {
		t.Fatalf("email document jobs = %#v, error=%v", jobs, err)
	}
	var runs, claims, payments, invoices int
	if err := fixture.store.DB().QueryRow(`
		SELECT
			(SELECT count(*) FROM ai_runs WHERE tenant_id = ?),
			(SELECT count(*) FROM claim_sets WHERE tenant_id = ?),
			(SELECT count(*) FROM payments WHERE tenant_id = ?),
			(SELECT count(*) FROM invoices WHERE tenant_id = ?)
	`, fixture.tenant.TenantID, fixture.tenant.TenantID, fixture.tenant.TenantID, fixture.tenant.TenantID).Scan(
		&runs, &claims, &payments, &invoices,
	); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || claims != 0 || payments != 0 || invoices != 0 {
		t.Fatalf("archive bypassed processing/review boundary: runs=%d claims=%d payments=%d invoices=%d",
			runs, claims, payments, invoices)
	}

	messageContent, err := fixture.service.OpenMessage(context.Background(), fixture.tenant, result.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	downloadedRaw, err := ioReadAllAndClose(messageContent.Body)
	if err != nil || !bytes.Equal(downloadedRaw, raw) || messageContent.MIME != "message/rfc822" {
		t.Fatalf("raw archive mismatch: mime=%q error=%v", messageContent.MIME, err)
	}
	attachmentContent, err := fixture.service.OpenAttachment(context.Background(), fixture.tenant, queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	downloadedPNG, err := ioReadAllAndClose(attachmentContent.Body)
	if err != nil || !bytes.Equal(downloadedPNG, png) {
		t.Fatalf("attachment archive mismatch: error=%v", err)
	}
	if _, err := fixture.service.OpenAttachment(context.Background(), fixture.tenant, empty.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("empty attachment download error = %v", err)
	}

	foreign := domain.TenantContext{TenantID: "00000000-0000-4000-8000-000000000099", UserID: fixture.tenant.UserID, Role: domain.RoleOwner}
	if _, err := fixture.service.OpenMessage(context.Background(), foreign, result.MessageID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-tenant raw error = %v", err)
	}
	if _, err := fixture.service.OpenAttachment(context.Background(), foreign, queued.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-tenant attachment error = %v", err)
	}
	finance := fixture.tenant
	finance.Role = domain.RoleMember
	if _, err := fixture.service.ListSources(context.Background(), finance); err != nil {
		t.Fatalf("finance source read = %v", err)
	}
	retired := fixture.tenant
	retired.Role = domain.Role("viewer")
	if _, err := fixture.service.ListSources(context.Background(), retired); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("retired role source read error = %v", err)
	}
	// 邮箱是每个成员自己的：成员可以登记。
	memberRegistration := validEmailRegistration()
	memberRegistration.MailboxAddress = "member-own@example.invalid"
	if _, err := fixture.service.Register(context.Background(), RegisterInput{
		Tenant: finance, Registration: memberRegistration,
		IdempotencyKey: "finance-register", RequestID: "finance-register-request",
	}); err != nil {
		t.Fatalf("member registration error = %v", err)
	}

	assertArchiveAuditIsSafe(t, fixture.store, fixture.tenant.TenantID)
	assertEmailRowsImmutable(t, fixture.store, result.MessageID, queued.ID, source.ID)

	deletion := documents.NewDeletionService(
		fixture.store, fixture.objects, fixture.store, system.IDGenerator{}, emailTestClock{now: fixture.now.Add(2 * time.Hour)},
	)
	if err := deletion.Delete(context.Background(), fixture.tenant, queued.DocumentID, "delete-email-document"); err != nil {
		t.Fatal(err)
	}
	page, err := fixture.service.ListMessages(context.Background(), fixture.tenant, source.ID, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range page.Items {
		for _, attachment := range message.Attachments {
			if attachment.OriginalName == "invoice.png" &&
				(attachment.DocumentID != "" || attachment.ProcessingStatus != domain.EmailAttachmentArchivedOnly ||
					attachment.SafeReasonCode != "document_deleted") {
				t.Fatalf("detached attachment = %#v", attachment)
			}
		}
	}
	preserved, err := fixture.service.OpenAttachment(context.Background(), fixture.tenant, queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	preservedPNG, err := ioReadAllAndClose(preserved.Body)
	if err != nil || !bytes.Equal(preservedPNG, png) {
		t.Fatalf("email-owned object was deleted: %v", err)
	}
}

func TestEmailArchiveInfersGenericBinaryMIMEByExtension(t *testing.T) {
	pdfInfo := filepath.Join(t.TempDir(), "pdfinfo")
	if err := os.WriteFile(pdfInfo, []byte("#!/bin/sh\nprintf 'Pages: 1\\nEncrypted: no\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := newEmailIntegrationFixtureWithPDFInfo(t, pdfInfo)
	source := fixture.registerSource(t, "email-source-generic-binary")
	png, err := base64.StdEncoding.DecodeString(syntheticOnePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	raw := syntheticAttachmentsEmail("泛型二进制附件", []syntheticEmailAttachment{
		// 泛型声明 + 扩展名推断：两个 PDF 用不同内容，避免同租户 SHA-256 去重。
		{name: "invoice.pdf", contentType: "application/octet-stream", content: []byte("%PDF-1.7\nsynthetic generic pdf\n")},
		{name: "INVOICE.PDF", contentType: "application/octet-stream", content: []byte("%PDF-1.7\nsynthetic generic pdf uppercase\n")},
		// 扩展名像 PDF 但签名不符：只能归档。
		{name: "broken.pdf", contentType: "application/octet-stream", content: []byte("not a pdf")},
		// 泛型声明但扩展名不在推断表里：不支持识别。
		{name: "notes.txt", contentType: "application/octet-stream", content: []byte("synthetic note")},
		// 明确声明不是泛型：即使文件名是 .pdf 也不改判。
		{name: "declared.pdf", contentType: "text/plain", content: []byte("synthetic text")},
		// 下载别名声明按扩展名推断成图片。
		{name: "photo.jpg", contentType: "application/x-download", content: syntheticOnePixelJPEG(t)},
		{name: "logo.png", contentType: "application/force-download", content: png},
	})
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("7", 64), ReceivedAt: fixture.now.Add(time.Hour),
		Raw: bytes.NewReader(raw), RequestID: "archive-generic-binary",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != domain.EmailMessageArchived || len(result.Attachments) != 7 ||
		len(result.CreatedDocumentIDs) != 4 || len(result.CreatedJobIDs) != 4 {
		t.Fatalf("generic binary archive result = %#v", result)
	}
	for _, name := range []string{"invoice.pdf", "INVOICE.PDF", "photo.jpg", "logo.png"} {
		attachment := findAttachmentByName(t, result.Attachments, name)
		if attachment.ProcessingStatus != domain.EmailAttachmentQueued ||
			attachment.DocumentID == "" || attachment.JobID == "" {
			t.Fatalf("inferred attachment %q = %#v", name, attachment)
		}
	}
	// 附件记录保留邮件里的原始声明，审计不因推断而失真。
	if attachment := findAttachmentByName(t, result.Attachments, "invoice.pdf"); attachment.DeclaredMIME != "application/octet-stream" {
		t.Fatalf("attachment declared MIME was rewritten: %#v", attachment)
	}
	broken := findAttachmentByName(t, result.Attachments, "broken.pdf")
	if broken.ProcessingStatus != domain.EmailAttachmentArchivedOnly || broken.SafeReasonCode != "document_signature_mismatch" {
		t.Fatalf("broken generic PDF = %#v", broken)
	}
	for _, name := range []string{"notes.txt", "declared.pdf"} {
		attachment := findAttachmentByName(t, result.Attachments, name)
		if attachment.ProcessingStatus != domain.EmailAttachmentArchivedOnly || attachment.SafeReasonCode != "unsupported_attachment_type" {
			t.Fatalf("non-inferable attachment %q = %#v", name, attachment)
		}
	}

	// 数据库里附件保存原始声明，Document 保存推断出的有效 MIME（declared=detected）。
	rows, err := fixture.store.DB().Query(`
		SELECT original_name, declared_mime, processing_status, COALESCE(safe_reason_code, '')
		FROM email_attachments WHERE tenant_id = ? AND email_message_id = ?
	`, fixture.tenant.TenantID, result.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	storedAttachments := map[string]struct{ mime, status, reason string }{}
	for rows.Next() {
		var name, declared, status, reason string
		if err := rows.Scan(&name, &declared, &status, &reason); err != nil {
			t.Fatal(err)
		}
		storedAttachments[name] = struct{ mime, status, reason string }{
			mime: declared, status: status, reason: reason,
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for name, expected := range map[string]struct{ mime, status, reason string }{
		"invoice.pdf":  {"application/octet-stream", "queued", ""},
		"INVOICE.PDF":  {"application/octet-stream", "queued", ""},
		"broken.pdf":   {"application/octet-stream", "archived_only", "document_signature_mismatch"},
		"notes.txt":    {"application/octet-stream", "archived_only", "unsupported_attachment_type"},
		"declared.pdf": {"text/plain", "archived_only", "unsupported_attachment_type"},
		"photo.jpg":    {"application/x-download", "queued", ""},
		"logo.png":     {"application/force-download", "queued", ""},
	} {
		if storedAttachments[name] != expected {
			t.Fatalf("stored attachment %q = %#v, want %#v", name, storedAttachments[name], expected)
		}
	}

	documentRows, err := fixture.store.DB().Query(`
		SELECT original_name, declared_mime, detected_mime
		FROM documents WHERE tenant_id = ?
	`, fixture.tenant.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer documentRows.Close()
	storedDocuments := map[string]string{}
	for documentRows.Next() {
		var name, declared, detected string
		if err := documentRows.Scan(&name, &declared, &detected); err != nil {
			t.Fatal(err)
		}
		if declared != detected {
			t.Fatalf("document MIME columns diverged: %s declared=%q detected=%q", name, declared, detected)
		}
		storedDocuments[name] = declared
	}
	if err := documentRows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(storedDocuments) != 4 {
		t.Fatalf("stored documents = %d, want 4", len(storedDocuments))
	}
	for name, expected := range map[string]string{
		"invoice.pdf": "application/pdf",
		"INVOICE.PDF": "application/pdf",
		"photo.jpg":   "image/jpeg",
		"logo.png":    "image/png",
	} {
		if storedDocuments[name] != expected {
			t.Fatalf("stored document %q MIME = %q, want %q", name, storedDocuments[name], expected)
		}
	}
	// 队列附件必须同时链到同一租户下的 Document 和 queued 的 document_process Job。
	var linkedJobs int
	if err := fixture.store.DB().QueryRow(`
		SELECT count(*)
		FROM email_attachments a
		JOIN documents d ON d.tenant_id = a.tenant_id AND d.id = a.document_id
		JOIN processing_jobs j ON j.tenant_id = d.tenant_id AND j.document_id = d.id
		WHERE a.tenant_id = ? AND a.email_message_id = ?
			AND a.processing_status = 'queued'
			AND j.kind = 'document_process' AND j.status = 'queued'
	`, fixture.tenant.TenantID, result.MessageID).Scan(&linkedJobs); err != nil || linkedJobs != 4 {
		t.Fatalf("linked queued attachments/documents/jobs = %d, error=%v", linkedJobs, err)
	}
}

func TestEmailArchiveDecodesRFC2231GBKAttachmentName(t *testing.T) {
	pdfInfo := filepath.Join(t.TempDir(), "pdfinfo")
	if err := os.WriteFile(pdfInfo, []byte("#!/bin/sh\nprintf 'Pages: 1\\nEncrypted: no\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := newEmailIntegrationFixtureWithPDFInfo(t, pdfInfo)
	source := fixture.registerSource(t, "email-source-rfc2231-gbk")
	raw := []byte(strings.Join([]string{
		"From: sender@example.invalid",
		"To: finance@example.invalid",
		"Subject: =?GBK?B?tefX07eixrE=?=",
		"Content-Type: multipart/mixed; boundary=gbk",
		"",
		"--gbk",
		"Content-Type: application/pdf",
		"Content-Disposition: attachment; filename*=GBK''%B5%E7%D7%D3%B7%A2%C6%B1.pdf",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nsynthetic gbk pdf\n")),
		"--gbk--",
		"",
	}, "\r\n"))
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("d", 64), ReceivedAt: fixture.now,
		Raw: bytes.NewReader(raw), RequestID: "rfc2231-gbk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Attachments) != 1 {
		t.Fatalf("attachments = %#v", result.Attachments)
	}
	attachment := result.Attachments[0]
	if attachment.OriginalName != "电子发票.pdf" || attachment.ProcessingStatus != domain.EmailAttachmentQueued ||
		attachment.DocumentID == "" || attachment.JobID == "" {
		t.Fatalf("decoded attachment = %#v", attachment)
	}
	var name, declared, detected string
	if err := fixture.store.DB().QueryRow(`
		SELECT original_name, declared_mime, detected_mime FROM documents
		WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, attachment.DocumentID).Scan(&name, &declared, &detected); err != nil {
		t.Fatal(err)
	}
	if name != "电子发票.pdf" || declared != "application/pdf" || detected != "application/pdf" {
		t.Fatalf("document = %q declared=%q detected=%q", name, declared, detected)
	}
	var kind, status, jobDocumentID string
	if err := fixture.store.DB().QueryRow(`
		SELECT kind, status, document_id FROM processing_jobs
		WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, attachment.JobID).Scan(&kind, &status, &jobDocumentID); err != nil {
		t.Fatal(err)
	}
	if kind != "document_process" || status != "queued" || jobDocumentID != attachment.DocumentID {
		t.Fatalf("job kind=%q status=%q document=%q", kind, status, jobDocumentID)
	}
	var subject string
	if err := fixture.store.DB().QueryRow(`
		SELECT subject FROM email_messages WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, result.MessageID).Scan(&subject); err != nil {
		t.Fatal(err)
	}
	if subject != "电子发票" {
		t.Fatalf("message subject = %q", subject)
	}
}

type syntheticRawEmailPart struct {
	headers []string
	body    string
}

func syntheticRawEmail(subject string, parts []syntheticRawEmailPart) []byte {
	lines := []string{
		"From: sender@example.invalid",
		"To: finance@example.invalid",
		"Subject: " + subject,
		"Date: Sun, 31 Aug 2026 10:20:30 +0800",
		"Content-Type: multipart/mixed; boundary=synthetic-raw",
		"",
	}
	for _, part := range parts {
		lines = append(lines, "--synthetic-raw")
		lines = append(lines, part.headers...)
		lines = append(lines, "", part.body)
	}
	lines = append(lines, "--synthetic-raw--", "")
	return []byte(strings.Join(lines, "\r\n"))
}

func TestEmailArchiveIsolatesAttachmentFailures(t *testing.T) {
	pdfInfo := filepath.Join(t.TempDir(), "pdfinfo")
	if err := os.WriteFile(pdfInfo, []byte("#!/bin/sh\nprintf 'Pages: 1\\nEncrypted: no\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := newEmailIntegrationFixtureWithPDFInfo(t, pdfInfo)
	source := fixture.registerSource(t, "email-source-attachment-isolation")
	goodPDF := []byte("%PDF-1.7\nsynthetic good pdf\n")
	// 未加引号的原始 GBK 文件名；Content-Disposition 参数解析会失败。
	rawGBKName := string([]byte{0xb5, 0xe7, 0xd7, 0xd3, 0xb7, 0xa2, 0xc6, 0xb1, '.', 'p', 'd', 'f'})
	raw := syntheticRawEmail("隔离测试", []syntheticRawEmailPart{
		{
			headers: []string{
				`Content-Type: application/pdf; name="bad-base64.pdf"`,
				`Content-Disposition: attachment; filename="bad-base64.pdf"`,
				"Content-Transfer-Encoding: base64",
			},
			body: "!!!not-base64!!!",
		},
		{
			headers: []string{
				`Content-Type: application/pdf; name="unknown-cte.pdf"`,
				`Content-Disposition: attachment; filename="unknown-cte.pdf"`,
				"Content-Transfer-Encoding: x-private",
			},
			body: "bytes",
		},
		{
			headers: []string{
				"Content-Type: application/pdf",
				"Content-Disposition: attachment; filename=" + rawGBKName,
			},
			body: "bytes",
		},
		{
			headers: []string{"Content-Type: text/plain; charset"},
			body:    "plain body",
		},
		{
			headers: []string{
				`Content-Type: application/pdf; name="good.pdf"`,
				`Content-Disposition: attachment; filename="good.pdf"`,
				"Content-Transfer-Encoding: base64",
			},
			body: base64.StdEncoding.EncodeToString(goodPDF),
		},
	})
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("e", 64), ReceivedAt: fixture.now,
		Raw: bytes.NewReader(raw), RequestID: "attachment-isolation",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != domain.EmailMessageArchived || len(result.Attachments) != 4 {
		t.Fatalf("archive result = %#v", result)
	}
	if result.Attachments[0].SafeReasonCode != "attachment_decode_failed" ||
		result.Attachments[1].SafeReasonCode != "attachment_decode_failed" ||
		result.Attachments[2].SafeReasonCode != "attachment_header_invalid" ||
		result.Attachments[2].OriginalName != "附件-003" {
		t.Fatalf("failure attachments = %#v", result.Attachments)
	}
	if result.Attachments[3].ProcessingStatus != domain.EmailAttachmentQueued ||
		result.Attachments[3].SafeReasonCode != "" || result.Attachments[3].DocumentID == "" || result.Attachments[3].JobID == "" {
		t.Fatalf("good attachment = %#v", result.Attachments[3])
	}

	rows, err := fixture.store.DB().Query(`
		SELECT part_index, original_name, processing_status, COALESCE(safe_reason_code, ''),
		       size_bytes, COALESCE(storage_key, ''), COALESCE(document_id, '')
		FROM email_attachments
		WHERE tenant_id = ? AND email_message_id = ?
		ORDER BY part_index
	`, fixture.tenant.TenantID, result.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type storedAttachment struct {
		name, status, reason, storage, document string
		size                                    int64
	}
	stored := map[int]storedAttachment{}
	for rows.Next() {
		var partIndex int
		var item storedAttachment
		if err := rows.Scan(&partIndex, &item.name, &item.status, &item.reason, &item.size, &item.storage, &item.document); err != nil {
			t.Fatal(err)
		}
		stored[partIndex] = item
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 4 {
		t.Fatalf("stored attachments = %#v", stored)
	}
	for index, wantReason := range map[int]string{1: "attachment_decode_failed", 2: "attachment_decode_failed", 3: "attachment_header_invalid"} {
		item := stored[index]
		if item.status != "archived_only" || item.reason != wantReason || item.size != 0 || item.storage != "" || item.document != "" {
			t.Fatalf("stored attachment %d = %#v", index, item)
		}
	}
	if good := stored[4]; good.status != "queued" || good.reason != "" || good.size != int64(len(goodPDF)) || good.storage == "" || good.document == "" {
		t.Fatalf("stored good attachment = %#v", good)
	}
	var jobKind, jobStatus, jobDocument string
	if err := fixture.store.DB().QueryRow(`
		SELECT kind, status, document_id FROM processing_jobs WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, result.Attachments[3].JobID).Scan(&jobKind, &jobStatus, &jobDocument); err != nil {
		t.Fatal(err)
	}
	if jobKind != "document_process" || jobStatus != "queued" || jobDocument != result.Attachments[3].DocumentID {
		t.Fatalf("job kind=%q status=%q document=%q", jobKind, jobStatus, jobDocument)
	}
	var documents, jobs int
	if err := fixture.store.DB().QueryRow(`
		SELECT (SELECT count(*) FROM documents WHERE tenant_id = ?),
		       (SELECT count(*) FROM processing_jobs WHERE tenant_id = ?)
	`, fixture.tenant.TenantID, fixture.tenant.TenantID).Scan(&documents, &jobs); err != nil || documents != 1 || jobs != 1 {
		t.Fatalf("documents=%d jobs=%d error=%v", documents, jobs, err)
	}
	var subject, messageStatus string
	if err := fixture.store.DB().QueryRow(`
		SELECT subject, status FROM email_messages WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, result.MessageID).Scan(&subject, &messageStatus); err != nil {
		t.Fatal(err)
	}
	if subject != "隔离测试" || messageStatus != "archived" {
		t.Fatalf("message subject=%q status=%q", subject, messageStatus)
	}
}

func TestEmailArchiveBlockedMessageKeepsSafeHeaders(t *testing.T) {
	fixture := newEmailIntegrationFixture(t)
	source := fixture.registerSource(t, "email-source-blocked-headers")
	raw := []byte(strings.Join([]string{
		"From: sender@example.invalid",
		"To: finance@example.invalid",
		"Subject: 无边界邮件",
		"Date: Sun, 31 Aug 2026 10:20:30 +0800",
		"Content-Type: multipart/mixed",
		"",
		"body",
	}, "\r\n"))
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("f", 64), ReceivedAt: fixture.now,
		Raw: bytes.NewReader(raw), RequestID: "blocked-headers",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != domain.EmailMessageBlocked || result.SafeErrorCode != "email_mime_invalid" || len(result.Attachments) != 0 {
		t.Fatalf("blocked result = %#v", result)
	}
	var subject, sender, status, errorCode string
	var sentAt time.Time
	if err := fixture.store.DB().QueryRow(`
		SELECT subject, sender_address, sent_at, status, safe_error_code
		FROM email_messages WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, result.MessageID).Scan(&subject, &sender, &sentAt, &status, &errorCode); err != nil {
		t.Fatal(err)
	}
	if subject != "无边界邮件" || sender != "sender@example.invalid" ||
		!sentAt.Equal(time.Date(2026, 8, 31, 2, 20, 30, 0, time.UTC)) ||
		status != "blocked" || errorCode != "email_mime_invalid" {
		t.Fatalf("blocked message = subject=%q sender=%q sent=%s status=%q code=%q", subject, sender, sentAt, status, errorCode)
	}
	var attachments int
	if err := fixture.store.DB().QueryRow(`
		SELECT count(*) FROM email_attachments WHERE tenant_id = ? AND email_message_id = ?
	`, fixture.tenant.TenantID, result.MessageID).Scan(&attachments); err != nil || attachments != 0 {
		t.Fatalf("blocked attachments = %d error=%v", attachments, err)
	}
}

func TestEmailArchiveBlocksAttachmentLimitAndKeepsHeaders(t *testing.T) {
	fixture := newEmailIntegrationFixture(t)
	source := fixture.registerSource(t, "email-source-attachment-limit")
	parts := make([]syntheticRawEmailPart, 0, domain.MaxEmailAttachments+1)
	for index := 0; index <= domain.MaxEmailAttachments; index++ {
		name := fmt.Sprintf("f-%03d.txt", index)
		parts = append(parts, syntheticRawEmailPart{
			headers: []string{
				`Content-Type: text/plain; name="` + name + `"`,
				`Content-Disposition: attachment; filename="` + name + `"`,
			},
			body: "value",
		})
	}
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("9", 64), ReceivedAt: fixture.now,
		Raw: bytes.NewReader(syntheticRawEmail("超限邮件", parts)), RequestID: "attachment-limit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != domain.EmailMessageBlocked || result.SafeErrorCode != "email_attachment_limit_exceeded" || len(result.Attachments) != 0 {
		t.Fatalf("limit result = %#v", result)
	}
	var subject, sender, status, errorCode string
	var sentAt time.Time
	if err := fixture.store.DB().QueryRow(`
		SELECT subject, sender_address, sent_at, status, safe_error_code
		FROM email_messages WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, result.MessageID).Scan(&subject, &sender, &sentAt, &status, &errorCode); err != nil {
		t.Fatal(err)
	}
	if subject != "超限邮件" || sender != "sender@example.invalid" ||
		!sentAt.Equal(time.Date(2026, 8, 31, 2, 20, 30, 0, time.UTC)) ||
		status != "blocked" || errorCode != "email_attachment_limit_exceeded" {
		t.Fatalf("limit message = subject=%q sender=%q sent=%s status=%q code=%q", subject, sender, sentAt, status, errorCode)
	}
	var attachments, documents, jobs int
	if err := fixture.store.DB().QueryRow(`
		SELECT (SELECT count(*) FROM email_attachments WHERE tenant_id = ? AND email_message_id = ?),
		       (SELECT count(*) FROM documents WHERE tenant_id = ?),
		       (SELECT count(*) FROM processing_jobs WHERE tenant_id = ?)
	`, fixture.tenant.TenantID, result.MessageID, fixture.tenant.TenantID, fixture.tenant.TenantID).Scan(&attachments, &documents, &jobs); err != nil {
		t.Fatal(err)
	}
	if attachments != 0 || documents != 0 || jobs != 0 {
		t.Fatalf("limit persisted attachments=%d documents=%d jobs=%d", attachments, documents, jobs)
	}
}

func TestEmailArchiveArchivesInlineRelatedResources(t *testing.T) {
	pdfInfo := filepath.Join(t.TempDir(), "pdfinfo")
	if err := os.WriteFile(pdfInfo, []byte("#!/bin/sh\nprintf 'Pages: 1\\nEncrypted: no\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := newEmailIntegrationFixtureWithPDFInfo(t, pdfInfo)
	source := fixture.registerSource(t, "email-source-inline-related")
	logo, err := base64.StdEncoding.DecodeString(syntheticOnePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	goodPDF := []byte("%PDF-1.7\nsynthetic inline sibling pdf\n")
	relatedBody := strings.Join([]string{
		"--related",
		`Content-Type: image/png; name="logo.png"`,
		`Content-Disposition: inline; filename="logo.png"`,
		"Content-ID: <logo>",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(logo),
		"--related--",
		"",
	}, "\r\n")
	raw := syntheticRawEmail("内嵌资源", []syntheticRawEmailPart{
		{
			headers: []string{"Content-Type: multipart/related; boundary=related"},
			body:    relatedBody,
		},
		{
			headers: []string{
				`Content-Type: application/pdf; name="invoice.pdf"`,
				`Content-Disposition: attachment; filename="invoice.pdf"`,
				"Content-Transfer-Encoding: base64",
			},
			body: base64.StdEncoding.EncodeToString(goodPDF),
		},
	})
	result, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("7", 64), ReceivedAt: fixture.now,
		Raw: bytes.NewReader(raw), RequestID: "inline-related",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != domain.EmailMessageArchived || len(result.Attachments) != 2 {
		t.Fatalf("archive result = %#v", result)
	}
	inline := result.Attachments[0]
	if inline.OriginalName != "logo.png" || inline.ProcessingStatus != domain.EmailAttachmentArchivedOnly ||
		inline.SafeReasonCode != "inline_image" || inline.DocumentID != "" || inline.JobID != "" {
		t.Fatalf("inline attachment = %#v", inline)
	}
	if pdf := result.Attachments[1]; pdf.ProcessingStatus != domain.EmailAttachmentQueued || pdf.SafeReasonCode != "" || pdf.DocumentID == "" || pdf.JobID == "" {
		t.Fatalf("pdf attachment = %#v", pdf)
	}
	var inlineSize int64
	var inlineStatus, inlineStorage, inlineDocument, inlineReason string
	if err := fixture.store.DB().QueryRow(`
		SELECT size_bytes, processing_status, COALESCE(storage_key, ''), COALESCE(document_id, ''), COALESCE(safe_reason_code, '')
		FROM email_attachments WHERE tenant_id = ? AND email_message_id = ? AND part_index = 1
	`, fixture.tenant.TenantID, result.MessageID).Scan(&inlineSize, &inlineStatus, &inlineStorage, &inlineDocument, &inlineReason); err != nil {
		t.Fatal(err)
	}
	if inlineSize != int64(len(logo)) || inlineStatus != "archived_only" || inlineStorage == "" || inlineDocument != "" || inlineReason != "inline_image" {
		t.Fatalf("stored inline attachment = size=%d status=%q storage=%q document=%q reason=%q", inlineSize, inlineStatus, inlineStorage, inlineDocument, inlineReason)
	}
	var documents, jobs int
	if err := fixture.store.DB().QueryRow(`
		SELECT (SELECT count(*) FROM documents WHERE tenant_id = ?),
		       (SELECT count(*) FROM processing_jobs WHERE tenant_id = ?)
	`, fixture.tenant.TenantID, fixture.tenant.TenantID).Scan(&documents, &jobs); err != nil || documents != 1 || jobs != 1 {
		t.Fatalf("documents=%d jobs=%d error=%v", documents, jobs, err)
	}
	var subject string
	if err := fixture.store.DB().QueryRow(`
		SELECT subject FROM email_messages WHERE tenant_id = ? AND id = ?
	`, fixture.tenant.TenantID, result.MessageID).Scan(&subject); err != nil || subject != "内嵌资源" {
		t.Fatalf("subject=%q error=%v", subject, err)
	}
}

func TestEmailArchivePaginationConcurrencyAndBlockedMessages(t *testing.T) {
	fixture := newEmailIntegrationFixture(t)
	source := fixture.registerSource(t, "email-source-pagination")
	base := fixture.now.Add(time.Hour)
	for index := 0; index < 3; index++ {
		if _, err := fixture.service.Archive(context.Background(), ArchiveInput{
			TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
			ExternalMessageKey: strings.Repeat(string(rune('c'+index)), 64), ReceivedAt: base.Add(time.Duration(index) * time.Minute),
			Raw: bytes.NewReader(syntheticPlainEmail(fmt.Sprintf("合成-%d", index))), RequestID: fmt.Sprintf("page-%d", index),
		}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := fixture.service.ListMessages(context.Background(), fixture.tenant, source.ID, "", 2)
	if err != nil || len(first.Items) != 2 || first.NextCursor == "" || first.Items[0].Subject != "合成-2" {
		t.Fatalf("first page = %#v, error=%v", first, err)
	}
	second, err := fixture.service.ListMessages(context.Background(), fixture.tenant, source.ID, first.NextCursor, 2)
	if err != nil || len(second.Items) != 1 || second.NextCursor != "" || second.Items[0].Subject != "合成-0" {
		t.Fatalf("second page = %#v, error=%v", second, err)
	}
	invalidCursor := base64.RawURLEncoding.EncodeToString([]byte(`{"version":"email-message-cursor/1","received_at":"2026-08-31T00:00:00Z","id":"message"}{}`))
	if _, err := fixture.service.ListMessages(context.Background(), fixture.tenant, source.ID, invalidCursor, 2); err == nil {
		t.Fatal("cursor with trailing JSON was accepted")
	}
	if _, err := fixture.service.ListMessages(context.Background(), fixture.tenant, source.ID, "", 101); err == nil {
		t.Fatal("oversized page limit was accepted")
	}

	blocked, err := fixture.service.Archive(context.Background(), ArchiveInput{
		TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
		ExternalMessageKey: strings.Repeat("f", 64), ReceivedAt: base.Add(4 * time.Minute),
		Raw: bytes.NewReader([]byte("not a mail header")), RequestID: "blocked-message",
	})
	if err != nil || blocked.Status != domain.EmailMessageBlocked || blocked.SafeErrorCode != "email_mime_invalid" || len(blocked.Attachments) != 0 {
		t.Fatalf("blocked archive = %#v, error=%v", blocked, err)
	}

	concurrentRaw := syntheticPlainEmail("并发合成邮件")
	key := strings.Repeat("9", 64)
	results := make(chan ports.EmailArchiveResult, 8)
	errorsChannel := make(chan error, 8)
	var group sync.WaitGroup
	for index := 0; index < 8; index++ {
		index := index
		group.Add(1)
		go func() {
			defer group.Done()
			result, err := fixture.service.Archive(context.Background(), ArchiveInput{
				TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
				ExternalMessageKey: key, ReceivedAt: base.Add(5 * time.Minute),
				Raw: bytes.NewReader(concurrentRaw), RequestID: fmt.Sprintf("concurrent-%d", index),
			})
			results <- result
			errorsChannel <- err
		}()
	}
	group.Wait()
	close(results)
	close(errorsChannel)
	for err := range errorsChannel {
		if err != nil {
			t.Fatalf("concurrent archive error = %v", err)
		}
	}
	messageIDs := map[string]struct{}{}
	for result := range results {
		messageIDs[result.MessageID] = struct{}{}
	}
	if len(messageIDs) != 1 {
		t.Fatalf("concurrent message ids = %#v", messageIDs)
	}
	var count int
	if err := fixture.store.DB().QueryRow(`
		SELECT count(*) FROM email_messages
		WHERE tenant_id = ? AND email_source_id = ? AND external_message_key = ?
	`, fixture.tenant.TenantID, source.ID, key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("concurrent message count = %d, error=%v", count, err)
	}
}

func TestEmailArchiveCompensatesDatabaseAndObjectFailures(t *testing.T) {
	t.Run("database", func(t *testing.T) {
		fixture := newEmailIntegrationFixture(t)
		source := fixture.registerSource(t, "email-source-database-failure")
		if _, err := fixture.store.DB().Exec(`
			CREATE FUNCTION pg_temp.fail_email_message_insert() RETURNS trigger
			LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic_email_database_failure'; END; $$;
			CREATE TRIGGER fail_email_message_insert
			BEFORE INSERT ON email_messages
			FOR EACH ROW EXECUTE FUNCTION pg_temp.fail_email_message_insert()
		`); err != nil {
			t.Fatal(err)
		}
		_, err := fixture.service.Archive(context.Background(), ArchiveInput{
			TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
			ExternalMessageKey: strings.Repeat("d", 64), ReceivedAt: fixture.now.Add(time.Hour),
			Raw: bytes.NewReader(syntheticPlainEmail("数据库失败")), RequestID: "database-failure",
		})
		if err == nil {
			t.Fatal("database failure was ignored")
		}
		assertNoEmailArchiveResidue(t, fixture, source.ID)
	})

	t.Run("object", func(t *testing.T) {
		fixture := newEmailIntegrationFixture(t)
		source := fixture.registerSource(t, "email-source-object-failure")
		failingObjects := &failCommitObjectStore{ObjectStore: fixture.objects, failAt: 2}
		service := NewService(
			fixture.store, fixture.store, failingObjects, fixture.inspector,
			emailmime.Parser{}, system.IDGenerator{}, emailTestClock{now: fixture.now},
		)
		png, err := base64.StdEncoding.DecodeString(syntheticOnePixelPNG)
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.Archive(context.Background(), ArchiveInput{
			TenantID: fixture.tenant.TenantID, EmailSourceID: source.ID,
			ExternalMessageKey: strings.Repeat("e", 64), ReceivedAt: fixture.now.Add(time.Hour),
			Raw: bytes.NewReader(syntheticImageEmail("对象失败", png)), RequestID: "object-failure",
		})
		if err == nil || !strings.Contains(err.Error(), "commit email archive object") {
			t.Fatalf("object failure = %v", err)
		}
		assertNoEmailArchiveResidue(t, fixture, source.ID)
	})
}

func TestReadEmailRawEnforcesExactSizeBoundary(t *testing.T) {
	exact := bytes.Repeat([]byte{'x'}, int(domain.MaxEmailMessageBytes))
	read, err := readEmailRaw(bytes.NewReader(exact))
	if err != nil || int64(len(read)) != domain.MaxEmailMessageBytes {
		t.Fatalf("exact boundary = %d, error=%v", len(read), err)
	}
	tooLarge := append(exact, 'x')
	_, err = readEmailRaw(bytes.NewReader(tooLarge))
	var rule *domain.RuleError
	if !errors.As(err, &rule) || rule.Code != "email_message_too_large" || !errors.Is(err, domain.ErrPayloadTooLarge) {
		t.Fatalf("oversize error = %v", err)
	}
}

type emailIntegrationFixture struct {
	store      *postgresqladapter.Store
	objects    *localstorage.Store
	inspector  localstorage.Inspector
	service    Service
	tenant     domain.TenantContext
	now        time.Time
	objectRoot string
}

func newEmailIntegrationFixture(t *testing.T) emailIntegrationFixture {
	t.Helper()
	return newEmailIntegrationFixtureWithPDFInfo(t, "/bin/false")
}

// newEmailIntegrationFixtureWithPDFInfo 让需要走完 PDF 检查的用例注入最小 pdfinfo
// 替身；其余用例继续用 /bin/false，保证测试不依赖宿主机 Poppler。
func newEmailIntegrationFixtureWithPDFInfo(t *testing.T, pdfInfoPath string) emailIntegrationFixture {
	t.Helper()
	root := t.TempDir()
	store := postgresqltest.Open(t)
	now := time.Date(2026, 8, 31, 8, 0, 0, 0, time.UTC)
	owner := ports.BootstrapOwner{
		UserID: "00000000-0000-4000-8000-000000000301", TenantID: "00000000-0000-4000-8000-000000000302",
		Email: "owner@example.invalid", PasswordHash: "synthetic-only", DisplayName: "Owner",
		TenantName: "Synthetic", DefaultCurrency: domain.CurrencyCNY, Timezone: "UTC", CreatedAt: now,
	}
	if err := store.BootstrapOwner(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	objectRoot := filepath.Join(root, "objects")
	objects, err := localstorage.New(objectRoot)
	if err != nil {
		t.Fatal(err)
	}
	inspector, err := localstorage.NewInspector(objects, pdfInfoPath)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(
		store, store, objects, inspector, emailmime.Parser{}, system.IDGenerator{}, emailTestClock{now: now},
	)
	return emailIntegrationFixture{
		store: store, objects: objects, inspector: inspector, service: service,
		tenant: domain.TenantContext{TenantID: owner.TenantID, UserID: owner.UserID, Role: domain.RoleOwner},
		now:    now, objectRoot: objectRoot,
	}
}

func (f emailIntegrationFixture) registerSource(t *testing.T, idempotencyKey string) ports.EmailSource {
	t.Helper()
	result, err := f.service.Register(context.Background(), RegisterInput{
		Tenant: f.tenant, Registration: validEmailRegistration(),
		IdempotencyKey: idempotencyKey, RequestID: idempotencyKey + "-request",
	})
	if err != nil {
		t.Fatal(err)
	}
	return result.Source
}

func validEmailRegistration() domain.EmailSourceRegistration {
	return domain.EmailSourceRegistration{
		DisplayName: " 合成财务邮箱 ", MailboxAddress: "finance@example.invalid",
		IMAPHost: "IMAP.EXAMPLE.INVALID", IMAPPort: 993,
		TransportSecurity: domain.EmailTransportImplicitTLS,
	}
}

func syntheticMixedEmail(png []byte) []byte {
	return []byte(strings.Join([]string{
		"From: Synthetic Sender <sender@example.invalid>",
		"To: finance@example.invalid",
		"Date: Sun, 31 Aug 2026 10:20:30 +0800",
		"Subject: =?UTF-8?B?5ZCI5oiQ6LSm5Y2V?=",
		"Content-Type: multipart/mixed; boundary=synthetic",
		"",
		"--synthetic",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<img src=https://remote.invalid/private><script>ignored()</script>",
		"--synthetic",
		"Content-Type: image/png; name=invoice.png",
		"Content-Disposition: attachment; filename=invoice.png",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(png),
		"--synthetic",
		"Content-Type: text/plain; name=notes.txt",
		"Content-Disposition: attachment; filename=notes.txt",
		"",
		"synthetic note",
		"--synthetic",
		"Content-Type: image/png; name=forged.png",
		"Content-Disposition: attachment; filename=forged.png",
		"",
		"not a png",
		"--synthetic",
		"Content-Type: text/plain; name=empty.txt",
		"Content-Disposition: attachment; filename=empty.txt",
		"Content-Transfer-Encoding: base64",
		"",
		"",
		"--synthetic--",
		"",
	}, "\r\n"))
}

type syntheticEmailAttachment struct {
	name        string
	contentType string
	content     []byte
}

func syntheticAttachmentsEmail(subject string, attachments []syntheticEmailAttachment) []byte {
	lines := []string{
		"From: sender@example.invalid",
		"To: finance@example.invalid",
		"Subject: " + subject,
		"Content-Type: multipart/mixed; boundary=synthetic-attachments",
		"",
	}
	for _, attachment := range attachments {
		lines = append(lines,
			"--synthetic-attachments",
			"Content-Type: "+attachment.contentType+`; name="`+attachment.name+`"`,
			`Content-Disposition: attachment; filename="`+attachment.name+`"`,
			"Content-Transfer-Encoding: base64",
			"",
			base64.StdEncoding.EncodeToString(attachment.content),
		)
	}
	lines = append(lines, "--synthetic-attachments--", "")
	return []byte(strings.Join(lines, "\r\n"))
}

func syntheticOnePixelJPEG(t *testing.T) []byte {
	t.Helper()
	var content bytes.Buffer
	if err := jpeg.Encode(&content, image.NewRGBA(image.Rect(0, 0, 1, 1)), &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	return content.Bytes()
}

func syntheticImageEmail(subject string, png []byte) []byte {
	return []byte(strings.Join([]string{
		"From: sender@example.invalid",
		"Subject: " + subject,
		"Content-Type: image/png; name=invoice.png",
		"Content-Disposition: attachment; filename=invoice.png",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(png),
		"",
	}, "\r\n"))
}

func syntheticPlainEmail(subject string) []byte {
	return []byte("From: sender@example.invalid\r\nSubject: " + subject + "\r\nContent-Type: text/plain\r\n\r\nsynthetic body")
}

func findAttachmentByName(t *testing.T, items []ports.EmailAttachment, name string) ports.EmailAttachment {
	t.Helper()
	for _, item := range items {
		if item.OriginalName == name {
			return item
		}
	}
	t.Fatalf("attachment %q not found in %#v", name, items)
	return ports.EmailAttachment{}
}

func ioReadAllAndClose(reader interface {
	Read([]byte) (int, error)
	Close() error
}) ([]byte, error) {
	defer reader.Close()
	return io.ReadAll(reader)
}

func assertArchiveAuditIsSafe(t *testing.T, store *postgresqladapter.Store, tenantID string) {
	t.Helper()
	rows, err := store.DB().Query(`
		SELECT safe_metadata_json FROM audit_events
		WHERE tenant_id = ? AND action = 'email_message_archived'
	`, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var metadata string
		if err := rows.Scan(&metadata); err != nil {
			t.Fatal(err)
		}
		count++
		for _, privateValue := range []string{"合成账单", "sender@example.invalid", "invoice.png", "synthetic note"} {
			if strings.Contains(metadata, privateValue) {
				t.Fatalf("audit metadata exposed private value %q: %s", privateValue, metadata)
			}
		}
	}
	if err := rows.Err(); err != nil || count != 2 {
		t.Fatalf("archive audits = %d, error=%v", count, err)
	}
}

func assertEmailRowsImmutable(t *testing.T, store *postgresqladapter.Store, messageID, attachmentID, sourceID string) {
	t.Helper()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{query: "UPDATE email_messages SET subject = 'changed' WHERE id = ?", args: []any{messageID}},
		{query: "UPDATE email_attachments SET original_name = 'changed.txt' WHERE id = ?", args: []any{attachmentID}},
		{query: "UPDATE email_sources SET imap_host_normalized = 'changed.invalid' WHERE id = ?", args: []any{sourceID}},
	} {
		if _, err := store.DB().Exec(statement.query, statement.args...); err == nil {
			t.Fatalf("immutable row accepted mutation: %s", statement.query)
		}
	}
}

func assertNoEmailArchiveResidue(t *testing.T, fixture emailIntegrationFixture, sourceID string) {
	t.Helper()
	var messages, attachments, documentsCount, jobs, archiveAudits int
	if err := fixture.store.DB().QueryRow(`
		SELECT
			(SELECT count(*) FROM email_messages WHERE tenant_id = ? AND email_source_id = ?),
			(SELECT count(*) FROM email_attachments WHERE tenant_id = ?),
			(SELECT count(*) FROM documents WHERE tenant_id = ?),
			(SELECT count(*) FROM processing_jobs WHERE tenant_id = ?),
			(SELECT count(*) FROM audit_events WHERE tenant_id = ? AND action = 'email_message_archived')
	`, fixture.tenant.TenantID, sourceID, fixture.tenant.TenantID, fixture.tenant.TenantID,
		fixture.tenant.TenantID, fixture.tenant.TenantID).Scan(
		&messages, &attachments, &documentsCount, &jobs, &archiveAudits,
	); err != nil {
		t.Fatal(err)
	}
	if messages != 0 || attachments != 0 || documentsCount != 0 || jobs != 0 || archiveAudits != 0 {
		t.Fatalf("archive residue = messages:%d attachments:%d documents:%d jobs:%d audits:%d",
			messages, attachments, documentsCount, jobs, archiveAudits)
	}
	sources, err := fixture.service.ListSources(context.Background(), fixture.tenant)
	if err != nil || len(sources) != 1 || sources[0].Status != domain.EmailSourcePendingConnection || sources[0].LastArchivedAt != nil {
		t.Fatalf("source after failure = %#v, error=%v", sources, err)
	}
	regularFiles := 0
	if err := filepath.WalkDir(fixture.objectRoot, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			regularFiles++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if regularFiles != 0 {
		t.Fatalf("object store retained %d files", regularFiles)
	}
}

type failCommitObjectStore struct {
	ports.ObjectStore
	mu      sync.Mutex
	commits int
	failAt  int
}

func (s *failCommitObjectStore) Commit(ctx context.Context, staged ports.StagedObject, storageKey string) error {
	s.mu.Lock()
	s.commits++
	current := s.commits
	s.mu.Unlock()
	if current == s.failAt {
		return errors.New("synthetic object commit failure")
	}
	return s.ObjectStore.Commit(ctx, staged, storageKey)
}

type emailTestClock struct{ now time.Time }

func (c emailTestClock) Now() time.Time { return c.now }

func emailMigrationsDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../../../../infra/migrations"))
}
