package startup

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/localstorage"
	postgresqladapter "github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/postgresql"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/testsupport/postgresqltest"
)

const (
	startupTenantID     = "00000000-0000-4000-8000-0000000009a1"
	startupUserID       = "00000000-0000-4000-8000-0000000009a2"
	startupSourceID     = "00000000-0000-4000-8000-0000000009a3"
	startupMessageID    = "00000000-0000-4000-8000-0000000009a4"
	startupAuditID      = "00000000-0000-4000-8000-0000000009a5"
	startupDocumentID   = "00000000-0000-4000-8000-0000000009a6"
	startupAttachmentID = "00000000-0000-4000-8000-0000000009a7"
)

func TestVerifyObjectStorageEmptyDatabasePasses(t *testing.T) {
	store := postgresqltest.Open(t)
	objects, err := localstorage.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyObjectStorage(context.Background(), store, objects, discardLogger(), t.TempDir()); err != nil {
		t.Fatalf("empty database = %v", err)
	}
}

func TestVerifyObjectStoragePassesWhenDocumentAndEmailObjectsExist(t *testing.T) {
	store := postgresqltest.Open(t)
	objects, err := localstorage.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedObjectReferences(t, store)
	for _, key := range []string{
		"tenants/" + startupTenantID + "/documents/" + startupDocumentID + "/original",
		"tenants/" + startupTenantID + "/email-messages/" + startupMessageID + "/raw.eml",
		"tenants/" + startupTenantID + "/email-messages/" + startupMessageID + "/attachments/" + startupAttachmentID + "/content",
	} {
		commitObject(t, objects, key)
	}
	if err := VerifyObjectStorage(context.Background(), store, objects, discardLogger(), t.TempDir()); err != nil {
		t.Fatalf("all objects exist = %v", err)
	}
}

func TestVerifyObjectStorageRejectsWhenEverySampleIsMissing(t *testing.T) {
	store := postgresqltest.Open(t)
	objects, err := localstorage.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedObjectReferences(t, store)
	path := t.TempDir()
	err = VerifyObjectStorage(context.Background(), store, objects, discardLogger(), path)
	if err == nil {
		t.Fatal("expected missing-objects failure")
	}
	var rule *domain.RuleError
	if !errors.As(err, &rule) || rule.Code != "objects_directory_mismatch" {
		t.Fatalf("error = %v", err)
	}
	message := err.Error()
	for _, forbidden := range []string{
		"tenants/", startupTenantID, startupDocumentID, startupMessageID, startupAttachmentID, "raw.eml", "content",
	} {
		if strings.Contains(message, forbidden) {
			t.Fatalf("missing-objects error leaked %q: %s", forbidden, message)
		}
	}
	if !strings.Contains(message, path) || !strings.Contains(message, "3") {
		t.Fatalf("missing-objects error lacks count/path: %s", message)
	}
}

func TestVerifyObjectStorageWarnsButPassesWhenPartiallyMissing(t *testing.T) {
	store := postgresqltest.Open(t)
	objects, err := localstorage.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedObjectReferences(t, store)
	commitObject(t, objects, "tenants/"+startupTenantID+"/documents/"+startupDocumentID+"/original")
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := VerifyObjectStorage(context.Background(), store, objects, logger, t.TempDir()); err != nil {
		t.Fatalf("partial missing = %v", err)
	}
	output := logs.String()
	if !strings.Contains(output, "sampled=3") || !strings.Contains(output, "missing=2") {
		t.Fatalf("warning = %q", output)
	}
	for _, forbidden := range []string{startupDocumentID, startupMessageID, startupAttachmentID, "raw.eml"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("warning leaked %q: %q", forbidden, output)
		}
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

func seedObjectReferences(t *testing.T, store *postgresqladapter.Store) {
	t.Helper()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	statements := []string{
		`INSERT INTO users (id, email, password_hash, display_name, created_at, updated_at)
		 VALUES (?, ?, 'synthetic', 'Synthetic User', ?, ?)`,
		`INSERT INTO tenants (id, name, default_currency, timezone, created_at, updated_at)
		 VALUES (?, 'Synthetic Tenant', 'CNY', 'Asia/Shanghai', ?, ?)`,
		`INSERT INTO memberships (tenant_id, user_id, role, status, created_at, updated_at)
		 VALUES (?, ?, 'owner', 'active', ?, ?)`,
		`INSERT INTO audit_events (id, tenant_id, actor_user_id, action, resource_type, resource_id, request_id, safe_metadata_json, created_at)
		 VALUES (?, ?, ?, 'email_message_archived', 'email_message', ?, 'synthetic-request', '{}'::jsonb, ?)`,
		`INSERT INTO documents (id, tenant_id, storage_key, original_name, declared_mime, detected_mime, size_bytes, sha256, page_count, status, created_by_user_id, created_at)
		 VALUES (?, ?, ?, 'synthetic.png', 'image/png', 'image/png', 1, ?, 1, 'stored', ?, ?)`,
		`INSERT INTO email_sources (id, tenant_id, display_name, mailbox_address_normalized, imap_host_normalized, imap_port, transport_security, status, idempotency_key, request_hash, created_by_user_id, created_at, last_archived_at, version)
		 VALUES (?, ?, 'Synthetic Mailbox', 'synthetic@example.invalid', 'imap.example.invalid', 993, 'implicit_tls', 'active', 'synthetic-key', ?, ?, ?, ?, 1)`,
		`INSERT INTO email_messages (id, tenant_id, email_source_id, external_message_key, raw_storage_key, raw_sha256, raw_size_bytes, subject, sender_address, received_at, status, audit_event_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, 1, 'synthetic subject', 'sender@example.invalid', ?, 'archived', ?, ?)`,
		`INSERT INTO email_attachments (id, tenant_id, email_message_id, part_index, storage_key, original_name, declared_mime, disposition, size_bytes, sha256, processing_status, safe_reason_code, created_at)
		 VALUES (?, ?, ?, 1, ?, 'synthetic.pdf', 'application/pdf', 'attachment', 1, ?, 'archived_only', 'unsupported_attachment_type', ?)`,
	}
	arguments := [][]any{
		{startupUserID, "startup@example.invalid", now, now},
		{startupTenantID, now, now},
		{startupTenantID, startupUserID, now, now},
		{startupAuditID, startupTenantID, startupUserID, startupMessageID, now},
		{startupDocumentID, startupTenantID, "tenants/" + startupTenantID + "/documents/" + startupDocumentID + "/original", strings.Repeat("a", 64), startupUserID, now},
		{startupSourceID, startupTenantID, strings.Repeat("b", 64), startupUserID, now, now},
		{startupMessageID, startupTenantID, startupSourceID, strings.Repeat("c", 64), "tenants/" + startupTenantID + "/email-messages/" + startupMessageID + "/raw.eml", strings.Repeat("d", 64), now, startupAuditID, now},
		{startupAttachmentID, startupTenantID, startupMessageID, "tenants/" + startupTenantID + "/email-messages/" + startupMessageID + "/attachments/" + startupAttachmentID + "/content", strings.Repeat("e", 64), now},
	}
	for index, statement := range statements {
		if _, err := store.DB().Exec(statement, arguments[index]...); err != nil {
			t.Fatalf("seed statement %d: %v", index, err)
		}
	}
}

func commitObject(t *testing.T, objects *localstorage.Store, key string) {
	t.Helper()
	staged, err := objects.Stage(context.Background(), bytes.NewReader([]byte("synthetic object")), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := objects.Commit(context.Background(), staged, key); err != nil {
		t.Fatal(err)
	}
}

var _ ObjectReferenceSource = (*postgresqladapter.Store)(nil)
var _ ObjectPresence = (*localstorage.Store)(nil)
var _ ports.ObjectStore = (*localstorage.Store)(nil)
