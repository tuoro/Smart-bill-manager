package postgresqladapter

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// sampledObjectReference 是启动守卫抽样的单个原件引用。
type sampledObjectReference struct {
	storageKey string
	createdAt  time.Time
}

// RecentObjectStorageKeys 返回最近创建的原件存储键。只查原件引用：
// documents 的原件、email_messages 的原始邮件、email_attachments 的附件对象。
// document_pages 的 derived_image_storage_key 是派生页图，不是原件；导出 spool
// 也不在数据库里，二者都不纳入采样。
//
// 每张表单独 ORDER BY created_at DESC LIMIT，最多返回 limit 行/表，再在内存里
// 按创建时间合并、去重，不遍历对象目录。这里有意不为采样加索引：本项目面向个人
// 和小团队，三张表的取前 N 行在启动时只需毫秒级；而新增迁移会让每次升级都必须
// 先备份并显式允许迁移，代价远大于收益。
func (s *Store) RecentObjectStorageKeys(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	queries := []string{
		`SELECT storage_key, created_at FROM documents ORDER BY created_at DESC LIMIT ?`,
		`SELECT raw_storage_key, created_at FROM email_messages ORDER BY created_at DESC LIMIT ?`,
		`SELECT storage_key, created_at FROM email_attachments
		 WHERE storage_key IS NOT NULL ORDER BY created_at DESC LIMIT ?`,
	}
	references := make([]sampledObjectReference, 0, limit*len(queries))
	for _, query := range queries {
		rows, err := s.db.QueryContext(ctx, query, limit)
		if err != nil {
			return nil, fmt.Errorf("query recent object references: %w", err)
		}
		for rows.Next() {
			var reference sampledObjectReference
			if err := rows.Scan(&reference.storageKey, &reference.createdAt); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan recent object reference: %w", err)
			}
			references = append(references, reference)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate recent object references: %w", err)
		}
		rows.Close()
	}
	sort.Slice(references, func(left, right int) bool {
		return references[left].createdAt.After(references[right].createdAt)
	})
	seen := make(map[string]struct{}, len(references))
	keys := make([]string, 0, limit)
	for _, reference := range references {
		if _, ok := seen[reference.storageKey]; ok {
			continue
		}
		seen[reference.storageKey] = struct{}{}
		keys = append(keys, reference.storageKey)
		if len(keys) == limit {
			break
		}
	}
	return keys, nil
}
