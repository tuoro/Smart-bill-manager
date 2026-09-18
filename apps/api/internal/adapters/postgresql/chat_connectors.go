package postgresqladapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

const chatConnectorColumns = `id, tenant_id, platform, display_name, coalesce(corp_id, ''), adopts_legacy_identities,
	app_key, encrypted_app_secret, detection_status, detection_checked_at, detection_safe_message, active, version,
	updated_by_user_id, created_at, updated_at`

func scanChatConnector(row interface{ Scan(...any) error }) (domain.ChatConnector, error) {
	var c domain.ChatConnector
	var checked sql.NullTime
	err := row.Scan(
		&c.ID, &c.TenantID, &c.Platform, &c.DisplayName, &c.CorpID, &c.AdoptsLegacyIdentities, &c.AppKey, &c.EncryptedAppSecret,
		&c.DetectionStatus, &checked, &c.DetectionMessage, &c.Active, &c.Version, &c.UpdatedByUserID,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return domain.ChatConnector{}, err
	}
	if checked.Valid {
		t := checked.Time
		c.DetectionCheckedAt = &t
	}
	return c, nil
}

func (s *Store) GetChatConnector(ctx context.Context, tenantID, id string) (domain.ChatConnector, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+chatConnectorColumns+` FROM chat_connectors WHERE tenant_id = ? AND id = ?`,
		tenantID, id)
	c, err := scanChatConnector(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ChatConnector{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.ChatConnector{}, fmt.Errorf("get chat connector: %w", err)
	}
	return c, nil
}

func (s *Store) ListChatConnectors(ctx context.Context, tenantID, platform string) ([]domain.ChatConnector, error) {
	return s.queryChatConnectors(ctx,
		`SELECT `+chatConnectorColumns+` FROM chat_connectors WHERE tenant_id = ? AND platform = ? ORDER BY created_at, id`,
		tenantID, platform)
}

func (s *Store) ListActiveChatConnectors(ctx context.Context) ([]domain.ChatConnector, error) {
	return s.queryChatConnectors(ctx,
		`SELECT `+chatConnectorColumns+` FROM chat_connectors WHERE active ORDER BY tenant_id, created_at, id`)
}

func (s *Store) queryChatConnectors(ctx context.Context, query string, args ...any) ([]domain.ChatConnector, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list chat connectors: %w", err)
	}
	defer rows.Close()
	result := make([]domain.ChatConnector, 0)
	for rows.Next() {
		c, err := scanChatConnector(rows)
		if err != nil {
			return nil, fmt.Errorf("scan chat connector: %w", err)
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func (t transaction) InsertChatConnector(ctx context.Context, c domain.ChatConnector) error {
	_, err := t.tx.ExecContext(ctx, `
		INSERT INTO chat_connectors
		(id, tenant_id, platform, display_name, app_key, encrypted_app_secret, detection_status,
		 detection_checked_at, detection_safe_message, active, version, updated_by_user_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', NULL, '', FALSE, 1, ?, ?, ?)`,
		c.ID, c.TenantID, c.Platform, c.DisplayName, c.AppKey, c.EncryptedAppSecret,
		c.UpdatedByUserID, c.CreatedAt, c.UpdatedAt)
	return chatConnectorWriteError("insert chat connector", err)
}

// 换凭据即重置：检测回到 pending、启用清零、版本递增。换了 AppKey 等于换了应用，
// 学到的企业也一并清掉，等新应用的第一条回调重新学。
func (t transaction) UpdateChatConnectorCredentials(ctx context.Context, c domain.ChatConnector, expectedVersion int64) error {
	result, err := t.tx.ExecContext(ctx, `
		UPDATE chat_connectors SET
		 display_name = ?,
		 corp_id = CASE WHEN app_key = ? THEN corp_id ELSE NULL END,
		 adopts_legacy_identities = adopts_legacy_identities AND app_key = ?,
		 app_key = ?,
		 encrypted_app_secret = ?,
		 detection_status = 'pending', detection_checked_at = NULL, detection_safe_message = '',
		 active = FALSE,
		 version = version + 1,
		 updated_by_user_id = ?,
		 updated_at = ?
		WHERE tenant_id = ? AND id = ? AND version = ?`,
		c.DisplayName, c.AppKey, c.AppKey, c.AppKey, c.EncryptedAppSecret, c.UpdatedByUserID, c.UpdatedAt,
		c.TenantID, c.ID, expectedVersion)
	if err := chatConnectorWriteError("update chat connector", err); err != nil {
		return err
	}
	return requireOneRow(result, domain.ErrVersionConflict)
}

func chatConnectorWriteError(action string, err error) error {
	if err == nil {
		return nil
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && postgresError.Code == "23505" &&
		postgresError.ConstraintName == "chat_connectors_platform_app_key_key" {
		return domain.ChatConnectorAppKeyTaken()
	}
	return fmt.Errorf("%s: %w", action, err)
}

func (t transaction) DeleteChatConnector(ctx context.Context, tenantID, id string, expectedVersion int64) error {
	result, err := t.tx.ExecContext(ctx, `
		DELETE FROM chat_connectors WHERE tenant_id = ? AND id = ? AND version = ?`,
		tenantID, id, expectedVersion)
	if err != nil {
		return fmt.Errorf("delete chat connector: %w", err)
	}
	return requireOneRow(result, domain.ErrVersionConflict)
}

func (t transaction) RecordChatConnectorDetection(
	ctx context.Context, tenantID, id, status, message string, expectedVersion int64, now time.Time,
) error {
	result, err := t.tx.ExecContext(ctx, `
		UPDATE chat_connectors
		SET detection_status = ?, detection_checked_at = ?, detection_safe_message = ?, updated_at = ?
		WHERE tenant_id = ? AND id = ? AND version = ?`,
		status, now, message, now, tenantID, id, expectedVersion)
	if err != nil {
		return fmt.Errorf("record chat connector detection: %w", err)
	}
	return requireOneRow(result, domain.ErrConflict)
}

func (t transaction) SetChatConnectorActive(
	ctx context.Context, tenantID, id string, active bool, expectedVersion int64, now time.Time,
) error {
	result, err := t.tx.ExecContext(ctx, `
		UPDATE chat_connectors SET active = ?, updated_at = ?
		WHERE tenant_id = ? AND id = ? AND version = ?`,
		active, now, tenantID, id, expectedVersion)
	if err != nil {
		return fmt.Errorf("set chat connector active: %w", err)
	}
	return requireOneRow(result, domain.ErrConflict)
}

func (t transaction) LearnChatConnectorCorp(ctx context.Context, id, appKey, corpID string) error {
	// 带上 AppKey：换了应用之后，旧连接迟到的回调不能把旧企业写到新应用上。
	var tenantID string
	var adopts bool
	err := t.tx.QueryRowContext(ctx, `
		SELECT tenant_id, adopts_legacy_identities FROM chat_connectors
		WHERE id = ? AND app_key = ? AND corp_id IS NULL
		FOR UPDATE`, id, appKey).Scan(&tenantID, &adopts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read chat connector for corp learning: %w", err)
	}
	if _, err := t.tx.ExecContext(ctx,
		`UPDATE chat_connectors SET corp_id = ?, adopts_legacy_identities = FALSE WHERE id = ?`,
		corpID, id); err != nil {
		return fmt.Errorf("learn chat connector corp: %w", err)
	}
	if !adopts {
		return nil
	}
	// 存量绑定只可能经由这个机器人建立，所以都属于它的企业。已有同地址的新绑定
	// （有人期间重新绑过）时跳过那一行，不撞主键。
	if _, err := t.tx.ExecContext(ctx, `
		UPDATE chat_identities legacy SET corp_id = ?
		WHERE legacy.tenant_id = ? AND legacy.corp_id = ''
		  AND NOT EXISTS (
		      SELECT 1 FROM chat_identities current
		      WHERE current.platform = legacy.platform AND current.corp_id = ?
		        AND current.external_user_id = legacy.external_user_id
		  )`, corpID, tenantID, corpID); err != nil {
		return fmt.Errorf("adopt legacy chat identities: %w", err)
	}
	return nil
}

func requireOneRow(result sql.Result, missing error) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return missing
	}
	return nil
}
