// Package startup 只放进程启动时的显式一致性检查，不承载业务运行逻辑。
package startup

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

// ObjectSampleSize 是启动守卫的抽样上限。20 个最近引用足够在全新安装（空库）
// 和挂错目录（一个都找不到）之间做出区分，同时把启动查询限制在几十行以内。
const ObjectSampleSize = 20

// ObjectReferenceSource 提供最近创建的原件存储键；生产实现是 PostgreSQL。
type ObjectReferenceSource interface {
	RecentObjectStorageKeys(ctx context.Context, limit int) ([]string, error)
}

// ObjectPresence 只检查存储键是否存在；生产实现是 localstorage。
type ObjectPresence interface {
	Exists(ctx context.Context, storageKey string) (bool, error)
}

// VerifyObjectStorage 在数据库迁移完成后、开始对外服务前抽样检查原件目录。
// 样本为空（全新安装）或全部存在时通过；全部不存在时拒绝启动，部分缺失时只告警。
//
// 部分缺失通常是另一类完整性问题，不是“整个目录挂错”的启动故障，所以不阻断。
// 错误与日志只带计数和目录路径，不带存储键、文件名、租户或用户数据。
func VerifyObjectStorage(
	ctx context.Context,
	source ObjectReferenceSource,
	objects ObjectPresence,
	logger *slog.Logger,
	objectsPath string,
) error {
	keys, err := source.RecentObjectStorageKeys(ctx, ObjectSampleSize)
	if err != nil {
		return fmt.Errorf("sample recent object references: %w", err)
	}
	if len(keys) == 0 {
		return nil
	}
	missing := 0
	for _, key := range keys {
		exists, err := objects.Exists(ctx, key)
		if err != nil {
			return domain.NewRuleError(
				"objects_directory_unavailable",
				fmt.Sprintf("无法检查抽样原件是否存在于 %s；请检查目录权限后重试", objectsPath),
				err,
			)
		}
		if !exists {
			missing++
		}
	}
	if missing == len(keys) {
		return domain.NewRuleError(
			"objects_directory_mismatch",
			fmt.Sprintf(
				"抽样检查了 %d 个最近的原件引用，但在 %s 中一个都找不到。"+
					"最常见的原因是升级时旧镜像留下的匿名卷没有挂上；"+
					"请按 docs/deployment.md 的「原件目录迁移」恢复后再启动。",
				len(keys), objectsPath,
			),
			nil,
		)
	}
	if missing > 0 && logger != nil {
		logger.Warn("object storage sample is partially missing; startup continues",
			"sampled", len(keys), "missing", missing)
	}
	return nil
}
