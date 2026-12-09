# ADR-0045：原件放在单一数据卷，启动时拒绝挂错目录

状态：已接受
日期：2026-12-09

## 背景

ADR-0014 把邮箱与附件纳入不可变 Source，M4 时期的 `9816dbd` 曾让原件单独占一个卷，`infra/compose` 的 `sbm_objects:/var/lib/sbm/objects` 就是那套设计。`e883017` 把安装方式改成只挂一个 `sbm-data:/var/lib/sbm`，README、根目录 Compose 和部署文档也改为“一个卷下有 `objects/`、`secrets/`、`config/`”，但镜像里的 `VOLUME ["/var/lib/sbm/objects"]` 没有删除。

结果是按新 README 部署的 v0.7.0 及更早镜像，Docker 会在具名数据卷之上再叠一个匿名卷。同一个具名卷挂到新容器上时卷根目录还在，`objects/` 却是空的：原件实际藏在匿名卷里。用 `docker run` 换容器或 `docker compose down` 再 `up` 后，数据库里的 Document、邮件原文和附件仍指向不存在的文件，属于静默损坏。

## 决策

### 1. 镜像不再声明原件卷

- 删除 `infra/docker/app.Dockerfile` 的 `VOLUME ["/var/lib/sbm/objects"]`。`objects/` 的创建和权限设置保留。
- 不能改成 `VOLUME ["/var/lib/sbm"]`：入口脚本要靠“`/var/lib/sbm` 或 `/var/lib/sbm/secrets` 是挂载点”来拒绝把主密钥写进容器可写层；如果镜像自己声明这个卷，每个容器都会得到匿名卷，主密钥持久化守卫会被架空。

### 2. 入口的持久化守卫

- `infra/docker/entrypoint.sh` 在创建配置/原件目录、处理主密钥之前检查：如果 `/var/lib/sbm` 和 `/var/lib/sbm/objects` 都不是挂载点，以稳定错误码 `data_directory_not_persistent` 拒绝启动，并提示挂载 `/var/lib/sbm`（推荐 `-v sbm-data:/var/lib/sbm`）或旧的 objects-only 布局。
- 接受两种持久化布局：单一 `/var/lib/sbm` 数据卷，或旧版只挂 `/var/lib/sbm/objects`。
- 两者同时是挂载点时，向 stderr 打一行非阻断提示：原件存在单独挂载的 `objects` 卷里，而不在 `/var/lib/sbm` 卷里；有意单独挂载（例如既有的 `sbm_objects` 卷）可忽略，否则指向部署文档的「原件目录迁移」。这种情况只来自显式配置：`docker run` 不继承匿名卷；本地实测（Docker 29.5、Compose 5.8）表明，镜像不再声明该卷后，Compose 重建容器也不会把旧匿名卷挂回来。因此老部署升级的风险不是双挂载，而是新容器看不到旧原件，由下面的启动守卫兜住。
- 没有环境变量或参数可以绕过这些守卫。

### 3. 启动时的原件一致性守卫

- 数据库连接已配置、迁移检查通过、对象存储初始化后，在开始对外服务前抽样最近创建的原件存储键。
- 范围是三张真正引用原件的表：`documents.storage_key`、`email_messages.raw_storage_key`、`email_attachments.storage_key`（`IS NOT NULL`）。`document_pages.derived_image_storage_key` 是派生页图，不是原件；export spool 是临时文件，二者都不纳入。
- 样本上限 20 个：三张表各按 `created_at DESC` 取至多 20 行，在内存中合并、去重后取 20 个。全新安装或没有任何原件时样本为空，直接通过。
- 样本非空且**一个都不存在**时，以稳定错误码 `objects_directory_mismatch` 拒绝启动。错误文本只包含样本计数和配置的 objects 目录，不含存储键、文件名、租户或用户数据；它明确指向 `docs/deployment.md` 的「原件目录迁移」。
- 部分存在时只记录一条带 `sampled`/`missing` 计数的警告并继续启动。部分缺失是另一类数据完整性问题，不是“整个目录挂错”的启动故障，不能把两种情况混在一起阻断。
- 检查过程中对象存储返回错误时，以 `objects_directory_unavailable` 拒绝启动，不把具体键或底层路径带进错误。
- setup 模式（数据库尚未配置、只运行首启配置服务）不进入常规启动路径，因此不执行该守卫。

### 4. 不在启动路径新增采样索引

曾考虑为三张表的 `created_at` 建索引以避免全表排序，但该迁移本身会触发项目的未执行迁移门禁：用户必须备份后显式设置 `SBM_ALLOW_MIGRATION=true`。为启动时读取至多 60 行而让每次升级都多走一次迁移门禁不划算，因此不新增采样索引；按个人/小团队规模，`ORDER BY created_at DESC LIMIT 20` 是毫秒级。查询仍只读样本，不遍历 objects 目录。

### 5. ObjectStore 端口上的存在性检查

- `ports.ObjectStore` 增加最小方法 `Exists(ctx, storageKey) (bool, error)`；`cmd/server` 只通过端口检查，不直接拼文件系统路径。
- `localstorage` 实现复用现有 `objectPath` 的键校验（拒绝绝对路径、`..` 和不规范路径），用 `Lstat` 只把普通文件算作存在；符号链接和目录算缺失，不引入新的路径穿越面。

### 6. Compose、发布工具与镜像检查

- `infra/compose/compose.yaml` 的应用改为 `sbm_data:/var/lib/sbm`，顶层卷改为 `sbm_data`。
- `infra/compose/compose.release.yaml` 的单一数据卷变量从 `SBM_OBJECTS_SOURCE` 改名为 `SBM_DATA_SOURCE`，默认 `sbm_data`，目标 `/var/lib/sbm`。
- 发布镜像、运行时、入口失败、性能、内存与本地发布证据工具的单卷断言同步到 `sbm_data`；运行时检查要求 `/var/lib/sbm` 挂载，而不是单独 `/var/lib/sbm/objects`。
- 镜像检查要求镜像不声明任何 `VOLUME`；至少不能声明 `/var/lib/sbm/objects`。这是防止再次出现匿名卷叠加的回归门禁。

## 后果

- 新部署只有一个数据卷；`objects/`、`secrets/`、`config/` 在同一卷下，备份/迁移边界更清楚。
- 老部署升级前必须把旧匿名卷里的原件迁移到 `sbm-data`。忘记迁移时，新版本会以 `objects_directory_mismatch` 拒绝启动，而不是带着空 objects 静默运行。
- 旧版只挂 `sbm_objects` 的布局仍被接受；用户可以继续使用，也可以按部署文档迁移到单卷。
- 单卷让“挂错目录”更易识别，但不会自动修复已存在的部分丢失；部分缺失只告警。

## 非目标

- 不自动迁移旧匿名卷：容器内看不到被匿名卷遮住的那部分目录，也无法跨卷复制；自动迁移会制造新的数据风险。
- 不区分匿名卷和具名卷：从容器内只能看到挂载点，无法判断卷名或来源；入口只说明原件存在哪个卷里，不推测卷的来源。
- 不自动删除旧匿名卷、旧具名卷或用户数据；删除必须由用户在确认新容器可读后手动执行。
- 不改变数据库、对象键、Document/Job 链路、备份与恢复契约。

## 验证

- 入口守卫与工具：`node --test tools/*.test.mjs` 覆盖入口失败判定 helper、镜像不声明卷、运行时单卷断言和旧双卷断言必须失败；`sh -n infra/docker/entrypoint.sh` 检查脚本语法。`data_directory_not_persistent` 的真实容器执行仍由发布前的镜像端到端验证覆盖。
- 启动守卫与本地存储：`TestVerifyObjectStorageEmptyDatabasePasses`、`TestVerifyObjectStoragePassesWhenDocumentAndEmailObjectsExist`、`TestVerifyObjectStorageRejectsWhenEverySampleIsMissing`、`TestVerifyObjectStorageWarnsButPassesWhenPartiallyMissing`、`TestStoreExistsChecksRegularObjectsAndRejectsTraversal`、`TestRunWithSetupModeDoesNotEnterApplication`。
- 关键不变量矩阵：`startup-object-storage-guard`，要求全部缺失时以 `objects_directory_mismatch` 拒绝且错误不含存储键、文件名或租户。
- 完整门禁仍包括 `go vet ./...`、`go test ./...`、`tools/check-critical-invariants.sh`、`tools/check-go-coverage.sh` 和发布工具测试。
- 本地端到端（2026-12-09，Docker 29.5、Compose 5.8）：测试镜像由 v0.7.0 压平后替换为本分支的 server 与入口脚本、不声明 VOLUME，运行配置逐项与 v0.7.0 一致。不挂卷时 `data_directory_not_persistent`；单卷部署换容器后原件仍在（v0.7.0 在这一步丢失）；双挂载打出提示；只挂 objects 的旧布局在挂载主密钥 secret 时正常启动。一个真实的 v0.7.0 Compose 实例（2 条 Document、4 个原件在匿名卷中）换镜像后，`docker run` 与 Compose 两种方式都以 `objects_directory_mismatch` 拒绝启动；按部署文档「新版本已经拒绝启动」恢复后，文件数与 sha256 一致，应用健康，两条 Document 的原件都在。
- 正式发布仍须走完整的发布镜像构建与发布检查；上面的测试镜像不替代它。
