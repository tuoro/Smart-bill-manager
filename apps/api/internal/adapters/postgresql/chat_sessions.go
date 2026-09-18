package postgresqladapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

const chatSessionColumns = `platform, corp_id, external_user_id, tenant_id, user_id, job_id,
	document_name, state, plan_json, expected_revision, queued_job_ids, reminded, started_at, updated_at`

func scanChatSession(row scanner) (ports.ChatSession, error) {
	var s ports.ChatSession
	var queue string
	var startedAt, updatedAt string
	if err := row.Scan(&s.Address.Platform, &s.Address.CorpID, &s.Address.ExternalUserID, &s.TenantID, &s.UserID, &s.JobID,
		&s.DocumentName, &s.State, &s.PlanJSON, &s.ExpectedRevision, &queue, &s.Reminded, &startedAt, &updatedAt); err != nil {
		return ports.ChatSession{}, err
	}
	if err := json.Unmarshal([]byte(queue), &s.QueuedJobIDs); err != nil {
		return ports.ChatSession{}, fmt.Errorf("parse chat session queue: %w", err)
	}
	var err error
	if s.StartedAt, err = time.Parse(time.RFC3339Nano, startedAt); err != nil {
		return ports.ChatSession{}, fmt.Errorf("parse chat session started_at: %w", err)
	}
	if s.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return ports.ChatSession{}, fmt.Errorf("parse chat session updated_at: %w", err)
	}
	return s, nil
}

func (s *Store) FindChatSession(ctx context.Context, address domain.ChatAddress) (ports.ChatSession, error) {
	session, err := scanChatSession(s.db.QueryRowContext(ctx,
		`SELECT `+chatSessionColumns+` FROM chat_sessions WHERE platform = ? AND corp_id = ? AND external_user_id = ?`,
		address.Platform, address.CorpID, address.ExternalUserID))
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ChatSession{}, domain.ErrNotFound
	}
	return session, err
}

// 回执对象只认聊天投进来的单据：网页上传的同一个人不该收到钉钉回执。成员停用后
// 也不再推送。
const chatRecipientSelect = `
	SELECT identity.platform, identity.corp_id, identity.external_user_id, identity.tenant_id, identity.user_id,
	       membership.role, job.id, document.original_name, job.status, coalesce(job.safe_error_message, '')
	FROM processing_jobs job
	JOIN documents document ON document.tenant_id = job.tenant_id AND document.id = job.document_id
	JOIN chat_identities identity ON identity.tenant_id = document.tenant_id
	                             AND identity.user_id = document.created_by_user_id
	JOIN memberships membership ON membership.tenant_id = identity.tenant_id
	                           AND membership.user_id = identity.user_id
	                           AND membership.status = 'active'
	WHERE document.ingestion_kind = 'dingtalk_message'`

func scanChatRecipient(row scanner) (ports.ChatRecipient, error) {
	var r ports.ChatRecipient
	err := row.Scan(&r.Identity.Platform, &r.Identity.CorpID, &r.Identity.ExternalUserID, &r.Identity.TenantID,
		&r.Identity.UserID, &r.Identity.Role, &r.JobID, &r.DocumentName, &r.JobStatus, &r.SafeError)
	return r, err
}

func (s *Store) FindChatRecipient(ctx context.Context, tenantID, jobID string) (ports.ChatRecipient, error) {
	r, err := scanChatRecipient(s.db.QueryRowContext(ctx,
		chatRecipientSelect+` AND job.tenant_id = ? AND job.id = ?`, tenantID, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ChatRecipient{}, domain.ErrNotFound
	}
	if err != nil {
		return ports.ChatRecipient{}, fmt.Errorf("find chat recipient: %w", err)
	}
	return r, nil
}

func (s *Store) ListResumableChatJobs(ctx context.Context, tenantID, userID string, limit int) ([]ports.ChatRecipient, error) {
	if limit < 1 {
		return nil, domain.ErrInvalidInput
	}
	rows, err := s.db.QueryContext(ctx, chatRecipientSelect+`
		AND job.tenant_id = ? AND document.created_by_user_id = ?
		AND job.status IN ('needs_review', 'blocked')
		ORDER BY document.created_at, job.id
		LIMIT ?`, tenantID, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("list resumable chat jobs: %w", err)
	}
	defer rows.Close()
	items := make([]ports.ChatRecipient, 0)
	for rows.Next() {
		item, err := scanChatRecipient(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// 提醒与超时按最后一次互动算，而不是从卡片推出的那一刻算：正在一问一答的人
// 不该在第 30 分钟被直接收走。
func (s *Store) ListStaleChatSessions(ctx context.Context, before time.Time, limit int) ([]ports.ChatSession, error) {
	if limit < 1 {
		return nil, domain.ErrInvalidInput
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+chatSessionColumns+` FROM chat_sessions WHERE updated_at < ? ORDER BY updated_at LIMIT ?`,
		before.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, fmt.Errorf("list stale chat sessions: %w", err)
	}
	defer rows.Close()
	items := make([]ports.ChatSession, 0)
	for rows.Next() {
		item, err := scanChatSession(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func queueJSON(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(ids)
	return string(encoded)
}

func (t transaction) InsertChatSession(ctx context.Context, s ports.ChatSession) error {
	result, err := t.tx.ExecContext(ctx, `
		INSERT INTO chat_sessions (`+chatSessionColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?::jsonb, FALSE, ?, ?)
		ON CONFLICT (platform, corp_id, external_user_id) DO NOTHING`,
		s.Address.Platform, s.Address.CorpID, s.Address.ExternalUserID, s.TenantID, s.UserID, s.JobID,
		s.DocumentName, s.State, planOrEmpty(s.PlanJSON), s.ExpectedRevision, queueJSON(s.QueuedJobIDs),
		s.StartedAt.UTC().Format(time.RFC3339Nano), s.UpdatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("insert chat session: %w", err)
	}
	return requireOneRow(result, domain.ErrConflict)
}

// 提醒标记不随普通更新清零：只有新单据开新会话时才重新从零算。
func (t transaction) UpdateChatSession(ctx context.Context, s ports.ChatSession) error {
	result, err := t.tx.ExecContext(ctx, `
		UPDATE chat_sessions SET
		 document_name = ?, state = ?, plan_json = ?::jsonb, expected_revision = ?,
		 queued_job_ids = ?::jsonb, updated_at = ?
		WHERE platform = ? AND corp_id = ? AND external_user_id = ? AND job_id = ?`,
		s.DocumentName, s.State, planOrEmpty(s.PlanJSON), s.ExpectedRevision,
		queueJSON(s.QueuedJobIDs), s.UpdatedAt.UTC().Format(time.RFC3339Nano),
		s.Address.Platform, s.Address.CorpID, s.Address.ExternalUserID, s.JobID)
	if err != nil {
		return fmt.Errorf("update chat session: %w", err)
	}
	return requireOneRow(result, domain.ErrConflict)
}

func planOrEmpty(value string) string {
	if value == "" {
		return "{}"
	}
	return value
}

// 提醒不算一次互动：不动 updated_at，否则超时会被提醒本身推迟。
func (t transaction) MarkChatSessionReminded(ctx context.Context, address domain.ChatAddress, jobID string, _ time.Time) error {
	_, err := t.tx.ExecContext(ctx,
		`UPDATE chat_sessions SET reminded = TRUE
		WHERE platform = ? AND corp_id = ? AND external_user_id = ? AND job_id = ?`,
		address.Platform, address.CorpID, address.ExternalUserID, jobID)
	if err != nil {
		return fmt.Errorf("mark chat session reminded: %w", err)
	}
	return nil
}

func (t transaction) DeleteChatSession(ctx context.Context, address domain.ChatAddress, jobID string) error {
	if _, err := t.tx.ExecContext(ctx,
		`DELETE FROM chat_sessions WHERE platform = ? AND corp_id = ? AND external_user_id = ? AND job_id = ?`,
		address.Platform, address.CorpID, address.ExternalUserID, jobID); err != nil {
		return fmt.Errorf("delete chat session: %w", err)
	}
	return nil
}
