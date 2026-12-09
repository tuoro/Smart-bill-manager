# Clean Slate 架构基线

ADR-0035 仅以 `AllocationWorkspace` 同一只读快照在 Web 纯函数派生非持久分配建议，展示与采用复用原编辑区及唯一完整计划校验器。分页/搜索不拼成第二候选库，初次 Review 不共用其生成时元数据；后端资格、余额、事务、权限、幂等与 Link 历史不变。

ADR-0034 的连续审核只增加 Web 的有界、用户/租户绑定内存工作集；只保存已加载任务 ID、顺序和本轮界面处理结果，逐项仍读现有 Review API。请求代次和取消只隔离页面生命周期，不复制领域校验或建立第二事实源；不新增服务器队列、接口、后台批量确认或数据库迁移。

B7/B8 结构增补见 ADR-0040/0032：目标查询使用 SQL 有界 keyset，提交重读显式目标；坏账为带不可变决定的业务元数据，Trip 删除保护从唯一活动关系图派生。

B6 已验收增补：[ADR-0030](decisions/0030-material-delivery-packages.md) 将精确清单查询、ZIP 应用编排和磁盘临时文件分别置于 PostgreSQL port、应用层和本地存储 adapter。一次 RR 快照固定业务范围；有界匿名文件句柄支持准备/一次下载，既不是数据库导出任务也不是新的权威数据源。

B5 增补（随 `v0.4.0` 发布）：[ADR-0029](decisions/0029-member-account-lifecycle.md) 复用全局 User、Membership、Session 与现有 Argon2/token；Tenant 锁保护最后 Owner，User 锁及已核验 hash 比较保护登录/改密。Owner 只管理本租户成员，受控本地恢复不是 Web 重置接口；client/session 统一认证代际，不建立第二身份源。

B4 增补（已本地验收）：[ADR-0028](decisions/0028-invoice-supporting-materials.md) 用 InvoiceMaterial 关系复用不可变 Document；无 Job 的辅助上传不进入 AI 链。材料编辑按 Invoice/Document 锁和聚合版本原子提交，精确文件发布意图以同一 PostgreSQL 事务锁核对恢复；报销提交固定材料集。原件权限、物理删除和精确备份共同更新，不新增文件数据源。

B3 增补（已本地验收）：[ADR-0027](decisions/0027-complete-fact-management.md) 用唯一有界分页链路替换固定 200 条列表。应用层规范筛选/校验作用域游标，PostgreSQL 按不可变入库时间/ID keyset 查询；详情以只读一致性快照组合当前 Fact、明细和关系，原件身份按独立来源权限输出。Web 不保存第二份全量账单；纠错、分配与软删除复用原用例。

B2 增补（已本地验收）：[ADR-0026](decisions/0026-confirmed-fact-correction.md) 在现有审核应用层增加“读取当前 Fact/来源 → 校验预览 → 显式确认”的纠错用例；复用字段、Evidence、重复检测与唯一自动归属实现。纠错不重开 Worker/Job，不创建第二套长期草稿或字段仓库。PostgreSQL 单事务保存完整 Claim/Review、纠错决定、当前投影、字段来源及选定分配撤销；先比较关联快照再更新，不能只依赖 Fact.version。预览绑定重复目标当前 ReviewDecision；发票表头与当前明细共用只读 RepeatableRead，避免混用纠错前后版本。

当前增补：B1 按 [ADR-0025](decisions/0025-explicit-manual-review.md) 已本地验收显式人工 Claim 入口；与 AI Claim 共享 Revision/Validation/Confirm，不创建平行 Fact 写入链。接管在 Job 锁与事务内协调页面准备和初始 Claim，幂等身份、真实来源和失败历史保留。

当前行程扩展以 ADR-0024 为准：人工费用容器与审核 TripEvidence Fact 分离，模型不得创建容器；管理、确定性支付自动归属及材料关系沿用唯一 PostgreSQL 事务/权限/历史机制，不伪造 Source 或引入旧兼容链。下文 Trip Fact 历史描述只指凭证。

状态：M0～M4 本地功能与本地发布准备已完成；PostgreSQL 17 是唯一关系数据源
适用对象：Smart Bill Manager 新系统
非适用对象：`backend-go/`、`frontend/` 和旧部署

## 架构目标

新系统采用模块化单体：一个部署单元、清晰领域边界、持久化任务和可替换基础设施端口。目标是确保财务事实只能由经过审核的候选结果产生，而不是追求微服务数量或技术新颖度。

## 系统上下文

```mermaid
flowchart LR
    Browser[浏览器] --> Web[Vue Web]
    Web --> API[Go API / 应用进程]
    API --> DB[(PostgreSQL 17)]
    API --> Files[(本地对象文件)]
    API --> Model[OpenAI-compatible API]
    API --> Mail[IMAP 邮箱]
```

当前系统启用 Browser、Web、API、PostgreSQL 17、本地文件存储、模型 API、IMAP 邮箱和钉钉 Stream 长连接。邮件归档、行程归属和报销工作流仍位于同一模块化单体。两个网络连接器都只依赖应用端口产生候选，不构成第二条写入路径；不为报销连接外部系统。真实邮箱已接通 IMAP，但大规模真实信箱联调仍在独立门禁之后。

## 目标目录

```text
apps/
├── api/
│   ├── cmd/server/
│   ├── cmd/bootstrap-owner/
│   └── internal/
│       ├── domain/
│       ├── application/
│       ├── ports/
│       ├── adapters/
│       └── transport/http/
└── web/
    └── src/
        ├── app/
        ├── features/
        ├── data/
        ├── ui/
        └── shared/
contracts/
├── openapi/
└── schemas/
docs/
infra/
├── docker/
└── migrations/
tests/
├── contract/
├── integration/
├── e2e/
└── evals/
tools/
```

版本号不进入永久目录名。旧目录在新架构开发期间存在于同一分支，也不能成为新代码依赖。

## 后端依赖方向

```mermaid
flowchart LR
    HTTP[transport/http] --> App[application]
    Worker[application worker] --> App
    App --> Domain[domain]
    App --> Ports[ports]
    Adapters[adapters] --> Ports
    Adapters --> Infra[(DB / Files / Model / Mail)]
```

### domain

负责实体、值对象、状态转换和无基础设施依赖的业务不变量。

- 不 import HTTP、数据库、文件系统或具体模型客户端。
- 金额、日期、状态和审核规则在这里拥有唯一实现。
- 不读取隐式全局状态。

### application

负责用例编排、事务边界、幂等、权限和跨端口流程。

- 每个用例显式接收 tenant、actor 和依赖接口。
- 创建 Fact 的事务只能从已确认 ReviewDecision 进入。
- 后台任务与 HTTP 入口复用同一用例，不复制业务规则。

### ports

定义 Repository、ObjectStore、BillExtractor、SecretCipher、Clock、IDGenerator 和 JobLease 等 M1 接口。`Claim Mapper` 是无基础设施依赖的薄应用组件，不是 Provider 端口。`MailSource` 是 M3 的未来端口，M1 不创建空接口或适配器。

- 接口按业务能力命名，不按供应商命名。
- 端口不得泄露 GORM、HTTP SDK 或供应商专属类型。

### adapters

实现 PostgreSQL、本地文件、OpenAI-compatible、加密和未来邮箱等端口。

- M1 每个端口只有一个生产实现。
- 禁止在业务层按供应商或存储类型分支。
- 外部错误在边界映射为稳定的内部错误类型。

### transport/http

负责 `/api/v1` 的解析、认证、状态码和响应序列化。

- 不直接访问数据库或对象文件。
- 不跨多个应用用例拼接隐式事务。
- 5xx 不返回内部错误、SQL、路径或 Provider 响应。

## 前端依赖方向

```mermaid
flowchart LR
    Pages[app / routes] --> Features[features]
    Features --> Data[data clients]
    Features --> UI[ui primitives]
    Features --> Shared[shared]
    Data --> Contract[generated contract types]
```

- `app` 只负责路由、会话装配、主题和全局错误边界。
- `features` 按里程碑创建；M1 只有 inbox、review、payments、invoices 和 settings，trips、email-sources、insights 到对应里程碑再新增。
- `data` 封装 API、缓存和请求取消，不包含页面布局。
- `ui` 是自有设计系统，不绑定默认组件库视觉。
- 页面不能成为请求、表单、轮询、弹窗和业务规则的第二实现位置。

## 运行时组成

M1 使用单个 API 进程：

- HTTP server；
- 持久化 Job 调度器；
- 最多两个默认 AI Job 执行槽；
- 租约恢复和优雅停机；
- PostgreSQL 与本地对象存储适配器。

不创建独立 Worker 服务。应用层用例与 Worker 装配分离，使未来可以增加独立进程，但当前 Compose 只有一个应用服务。

## 请求与任务边界

### 上传

1. 在系统边界验证大小、文件签名和 MIME。
2. 创建不可变 Document 身份并计算 SHA-256。
3. 将对象写入租户隔离的临时位置。
4. 在事务中创建 Document 元数据和 ProcessingJob。
5. 提交后原子移动或确认对象；失败时回收临时文件。

数据库与文件系统无法组成同一事务，因此所有补偿路径必须显式测试。

### 邮件归档（M3 首切片）

1. HTTP 只注册不含凭据的 EmailSource 描述符与读取租户归档；不存在邮件导入、同步或测试 fixture 路由。
2. 未来连接器依赖应用端口提交稳定不可逆外部键、接收时间和受 32 MiB 限制的原始 RFC 822 流；当前生产装配不提供网络连接器实现。
3. `email-mime-archive/1` 只做受限 MIME 结构与传输编码解析，不执行 HTML、远程资源、压缩包或正文语义；超深、超 part 或超附件边界时保存原文并显式 blocked。
4. 应用先暂存原始邮件和逐附件对象，再在一个数据库事务中写 EmailMessage、全部 EmailAttachment、新 Document/Job 与安全 AuditEvent。事务失败回收全部暂存对象。
5. 数据库成功后逐个提交对象；任一提交失败时事务补偿整个新消息聚合和本轮新 Document/Job，并删除已提交对象。既有精确重复 Document 不参与补偿。
6. 只有通过既有 Inspector 的图片/PDF 附件进入唯一 `document_process` 队列；正文内嵌资源只归档、不进入 Inspector；邮件正文、头字段和不支持附件不会进入模型。

```mermaid
flowchart LR
    FutureConnector[未来邮箱连接器\n当前未装配] --> Archive[Email Archive 应用端口]
    Archive --> Raw[(原始 RFC 822)]
    Archive --> Attachment[(不可变附件 Source)]
    Attachment -->|合法且需识别的图片/PDF| Document[既有 Document]
    Document --> Job[既有 ProcessingJob]
    Job --> Claim[既有 Claim / Review]
```

连接器只能依赖 Archive 端口，不能直接写数据库、对象存储、Document 或 Job。网络拨号、认证、远端游标、轮询与真实账号联调是后续独立门禁，不得以本地归档通过替代。

### 钉钉连接器

已装配的第一个网络连接器，位于 `internal/adapters/dingtalk`。同一条规矩：只依赖 `chatintake` 应用端口，不碰数据库、对象存储、Document 或 Job；它做的事只有翻译——把钉钉回调按 `msgtype` 分派为「兑换绑定码」「投递文件」或「对话输入」，再把结果翻译成回复文案（文案以 `docs/design/chat-intake-dialogue.md` 为准）。

```mermaid
flowchart LR
    DingTalk[钉钉 Stream
出站长连接] --> Handler[dingtalk.Handler]
    Handler -->|绑定码| Redeem[chatintake.RedeemBindingCode]
    Handler -->|文件/图片| Download[OpenAPI 两步下载]
    Handler -->|对话输入| Dialogue[chatdialogue.Handle]
    Download -->|字节探测类型| Receive[chatintake.Receive]
    Receive --> Document[既有 Document]
    Document --> Job[既有 ProcessingJob]
    Job -->|完成回执| Dialogue
    Dialogue --> Reviews[既有 reviews 用例]
```

凭据保存在 `chat_connectors`（AppSecret 由主密钥加密，与供应商 API Key 同一套），由面板新增→检测→启用。一个工作区可以有多个机器人（多家企业各一个）；`dingtalk.Manager` 按机器人起停连接，每条连接钉在它的工作区上，收到回调时学到机器人所属的企业，主动推送时按收件人的企业挑对机器人。

连接的生命周期由 `stream.go` 自己管理，不交给 SDK。SDK 的自动重连用 `context.Background()` 无限循环，主动关闭也会触发，停用或换凭据后旧连接会复活、抢走消息。这里只借用 SDK 的换取端点与帧编解码，拨号、保活、退避重连、关闭都绑在机器人的 ctx 上：ctx 结束即连接结束，之后不会有任何东西重新连上。

信任边界在应用层而不在连接器：只处理单聊（群聊只回一句引导），未绑定发送者一律拒收，每条消息都按「企业 + senderStaffId」重新认人并按成员此刻的真实角色鉴权，停用成员与绑在别的工作区的人在这里挡住，同租户 SHA 去重，连接器不复制任何一条。文件类型只看字节不看钉钉给的文件名。

识别完成后的回执与对话式审核已装配：Worker 完成 Job 后（包括模型调用失败）经 `ports.ChatNotifier` 主动推送结果或失败原因，后续的改字段、补缺失字段（ADR-0041 的人工摘录）、处理重复件、选择候选、填写分配金额与确认/作废由 `application/chatdialogue` 驱动，会话状态落在 `chat_sessions`。每人同时只有一份在办，其余排队；同一个人的消息、推送与超时扫描在进程内串行处理，确认与作废只提交用户看过的那一版。确认与作废复用与网页同一套审核用例，连接器不新增任何一条决定路径。

### AI 处理

1. Worker 获取带租约的 Job。
2. 创建 AiRun，冻结 ProviderConfig 版本与安全指纹、模型、显式输出模式、采样温度与深度推理设置、Prompt、Visible Text Schema、Provider-facing Schema 版本与 SHA-256、Claim Schema 和 Claim Mapper 版本。
3. 规范化图片/PDF 页面为经 8 位 RGBA 像素缓冲编码的版本化 PNG 模型副本，不修改原始 Source。
4. 唯一 OpenAI-compatible Adapter 从 `bill-visible-text/2` 确定性投影 `bill-visible-text-provider/2`，不出现供应商品牌分支；它按 ProviderConfig 显式选择 `json_schema` 或 `json_object`、发送 `temperature: 0` 或不发送、按配置发送一种关闭深度推理的参数或都不发，禁止失败后自动切换。
5. 模型按 `bill-visible-text-cn/5` 只返回文档类型、固定 Payment/Invoice/Trip 路径，以及每个非空字段的票面 `{text,page}`；不得返回独立 Evidence、归一化值、内部 Claim、归属建议或计算结果。Adapter 只硬拒绝无效 JSON、错误或多余根成员、错误版本/文档类型，以及 `json_schema` 模式的 strict 传输失败；不删除 `null`、补值、改名或修复嵌套字段。
6. 唯一 `claim-mapper/5` 把票面原文绑定为 Evidence，并确定性处理批准的币种/金额、日期、时间、时区、数量、null/缺失、数组顺序和审核专用补充字段；发票只有 `amount_with_tax` 能映射为 `total_minor`，Trip 日期只做表示法规范化，空白业务值不得计算。随后按 `document-claim/4` 执行字段与业务校验并保存 ClaimSet、FieldClaim、Evidence 和 ValidationResult。
7. 将 Job 转为 `needs_review`、`blocked` 或明确失败。只要根身份有效，单字段形状、页码、金额、日期、时区、Evidence、区段或补充字段问题必须保存为一个 blocked Claim 并保留其他正确字段；只有根级失败不创建 Claim。

M2 多页发票继续复用同一次模型请求和同一 Claim：同一逻辑 item 的不同字段可以引用相邻页面，本地从稳定 `item_key`、`sort_order` 与 Evidence 页码校验连续跨度和不倒退阅读顺序。分页计划只在读取时从 FieldClaim/Evidence/DocumentPage 派生；规范化单页通过显式 tenant 查询与原件相同的 reviewer 状态边界读取，不新增持久化页结论或第二模型调用。

### 行程容器、凭证与单据归属（ADR-0024）

1. 人工 Trip 由 Owner/Finance 通过行程管理应用服务创建/编辑，不伪造 Source 或 Fact。Trip 单据仍与 Payment/Invoice 共用既有上传、Claim、证据、校验及确认链，审核只创建 TripEvidence。
2. 确认事务按 Claim 类型创建 Payment、Invoice 或 TripEvidence。只有前两类提交金额分配计划；三类 Fact 都保留重复 resolution 与 FactFieldOrigin。材料 Link 独立关联凭证，一容器可容纳多张机票。
3. 归属读取端从未删除 Trip、Payment、Invoice、活动 PaymentInvoiceLink 与活动 TripFactAssignment 派生 `trip-attribution/1` 建议；不读取 Source 内容或调用模型。
4. 归属写端接受单 Fact 的目标 Trip、期望当前 Assignment 与 Fact version、理由、幂等键，并在 PostgreSQL SERIALIZABLE 事务与行锁中重检角色、租户、Fact/Trip 存活、活动唯一和期望快照。
5. assign 创建新 Link；move/unassign 先以一个决定终止旧 Link，move 再创建新 Link。Decision 和历史 Link 不可更新或删除，删除 Fact 使用删除 AuditEvent 终止活动 Link。
6. 候选读取使用不透明游标，默认 50、最大 100；排序和建议原因固定在 ADR-0015。并发变化不会被写端信任，陈旧 Link 必须冲突并要求刷新。
7. Payment 确认、行程日期/时区变更和恢复自动时，在同一事务中按精确交易时间与容器当地整日边界重算；SQL 条件限定受影响时间范围，100 个 ID 一批 keyset，不全量加载。唯一匹配才自动归入；重叠待人工；人工归属/禁止自动不被覆盖。

### M3 报销快照与确定性政策提示

1. Reimbursement 是 `application/reimbursements` 独立用例，不进入 AI Worker、Claim Mapper 或 Review 确认事务，也不提供模型、邮件或测试 fixture 自动创建入口。
2. 读取端口按显式 Trip 和 1～200 个活动 TripFactAssignment 加载未删除 Fact、选中范围内的活动 PaymentInvoiceLink、所选 Invoice 的活动辅助材料 Link/Document 身份，以及其他 submitted/reimbursed 报销成员；领域层唯一 `reimbursement-policy/2` 计算 Finding、按币种汇总和规范快照 hash。历史 `/1` 仅作为已存快照读取，不保留旧预检运行分支。
3. 预检只返回计算结果且不落库。提交端在 PostgreSQL `SERIALIZABLE` 事务内使用同一读取与领域算法重算，锁定受影响行，严格比较期望快照和完整 Finding key 确认，再原子写 Reimbursement、Item、Finding、Decision 和 AuditEvent。
4. Item 冻结 Trip/Assignment/Fact 的历史显示与金额快照，不参与当前 Fact 查询、余额或归属计算。当前 Fact、PaymentInvoiceLink 和 TripFactAssignment 始终是提交前预检的唯一实时来源。
5. 当前报销状态保存在 Reimbursement；每次合法变化必须与一个不可变 Decision 在同一事务内更新状态和版本。相同 Trip 同时最多一个 submitted，陈旧状态/版本或并发唯一冲突全部回滚。
6. 列表使用不透明游标默认 50、最大 100；详情读取不可变 Item/Finding/Decision 历史。软删除 Trip/Fact 不删除历史快照，响应明确来源已删除。

```mermaid
flowchart LR
    Trip[人工 Trip 容器] --> Assignment[活动 TripFactAssignment]
    Assignment --> Selection[用户显式选择]
    Selection --> Policy[reimbursement-policy/2]
    Policy --> Preview[不落库预检]
    Preview --> Confirm[完整 Finding 确认]
    Confirm --> Reimbursement[不可变报销快照]
    Reimbursement --> Decision[追加状态 Decision]
```

详细选择、提示、状态和失败边界见 `docs/decisions/0016-reimbursement-workflow-policy-findings.md`。

### M4 确定性 Fact 洞察与筛选查询

1. `application/insights` 是独立只读用例；它不进入 AI、Claim、Review、分配、归属或报销写链，也不提供任何写回端口。
2. PostgreSQL 适配器在一个 `REPEATABLE READ READ ONLY` 事务中，从未删除 Payment/Invoice、活动 PaymentInvoiceLink 和活动 TripFactAssignment 生成每个 Fact 唯一的当前投影；可选 `trip_id` 也在该快照内校验为同租户未删除 Trip。
3. 领域层唯一 `fact-insights/1` 校验投影、确定分配状态、按币种与 Fact 类型分别安全聚合，并按固定排序分页；数据库只提供权威当前行，不保存汇总副本。
4. 应用层规范化筛选，并以 `fact-insight-cursor/1` 的筛选 hash 和最后排序键保护游标。筛选变化、非法边界或不存在的游标边界明确失败，不静默回退。
5. HTTP 只提供一个严格单值查询端点；Web `/insights` 复用同一响应中的汇总和当前页。Owner/Finance/Viewer 读取，Reviewer 拒绝；只读请求不写 AuditEvent。
6. 金额只使用整数最小单位；Payment 与 Invoice、不同币种始终分组，不换汇、不形成总计。累计越过安全整数上限或持久化不变量破坏时整次查询失败。

```mermaid
flowchart LR
    Fact[当前 Payment / Invoice] --> Snapshot[PostgreSQL 同一读快照]
    Link[活动金额 Link] --> Snapshot
    Assignment[活动行程归属] --> Snapshot
    Snapshot --> Domain[fact-insights/1]
    Domain --> Summary[按币种与类型汇总]
    Domain --> Page[稳定 Fact 明细页]
```

完整筛选、游标、权限和失败边界见 `docs/decisions/0017-deterministic-fact-insights-and-query.md`。

### M4 认证停机备份与恢复激活

1. 备份只在应用已停止写入并完成显式停机确认后执行；固定 PostgreSQL 17 工具创建一致性 dump，对象集合在同一停写窗口内冻结。数据库连接与对象 staging 不能依赖数据库旁的单机锁文件。
2. 备份适配器从四个权威引用来源生成唯一对象集合：Document、DocumentPage、EmailMessage 原文与非空 EmailAttachment。共享对象按 key 去重并要求哈希/已知大小一致；该集合必须与 `objects/` 的普通文件精确相等，`staging/` 和 `trash/` 必须为空。
3. 数据包只持有 PostgreSQL 自包含 dump、已提交对象和当前版本认证清单；主密钥仍在独立数据源，由操作者单独提供。清单使用主密钥域分离派生的 HMAC 认证并携带随机 `backup_set_id`，数据包本身没有伪造清单或集合身份的能力。
4. 数据库检查同时覆盖固定服务端/工具 major、迁移文件集合、`schema_migrations`、PostgreSQL Schema 身份、全部表数量、约束身份和审计链；SQLite 清单、旧清单或旧数据库没有兼容读取路径。
5. 按 ADR-0033，在 dump 写入前先在全新 PostgreSQL 目标内提交 `sbm_restore.state=incomplete`，与迁移共享事务 advisory lock。普通连接、迁移和各写入入口拒绝未激活副本；恢复只通过本轮专用控制器操作它，不恢复 SQLite 运行锁或设置绕过开关。
6. 离线快照复核完成后失效 Session 与未消费邀请，再复核允许的增量。对象树携带无状态的恢复配对身份；对象和独立主密钥均发布、同步并后检后，最后以 PostgreSQL 事务把唯一状态改为 complete。启动时在创建对象目录之前校验数据库与对象身份。操作 Schema 和配对文件不进业务备份，每次新恢复重新建立，不把跨资源发布伪装为单文件 rename。
7. M4 演练以恰好 1,000 个实际纯合成 Document 原件、2 个派生页、1,004 条对象引用、1,003 个唯一物理对象和 RPO 0 验证 30 分钟 RTO。备份边界必须从绑定 exercise/model/mode/instance 的挂起回环 Provider 精确观察 0→1 次提取；数据包创建后、首次独立 verify 前启动唯一时钟。恢复副本先证明原快照可查询下载，再继续租约和审核。既有行稳定摘要、旧 Session 清零、新 Session、目标租约接管、AiRun 终止与唯一闭合 Fact 链分别对账，不冒充原始清单逐字相等。

完整恢复集合、CLI 安全输出、失败边界和演练数据见 `docs/decisions/0018-authenticated-offline-backup-and-recovery.md` 与 `docs/backup-restore.md`。

### M2 批量上传编排

多 Document 批量上传不是新的服务端领域命令。Web 对一次选择的 1–20 个文件建立临时有序列表，并逐项调用唯一 `POST /api/v1/documents`；前一项终止后才发送后一项。每个请求继续独立执行既有暂存、边界校验、同租户 SHA-256 判重、Document/ProcessingJob 事务和对象提交补偿，中间失败不形成批次回滚，也不阻止后续项。

客户端只保存本批次内的 `waiting`、`uploading`、`queued`、`duplicate` 或 `rejected` 反馈，完成后刷新服务端队列。第 21 项及以后与浏览器可确定的单文件超限都必须成为显式拒绝行；签名、MIME 和最终大小仍由服务端权威校验。架构不新增 Batch 实体、数据库迁移、服务端批量 multipart、批次级幂等或并行调度；详细边界见 `docs/decisions/0012-client-orchestrated-batch-upload.md`。

### 审核与 Fact

1. 用户读取 ClaimSet 和验证结果。
2. 用户修订在一个事务中产生包含当前类型全部 Schema 字段、适用证据和历史路径墓碑的完整 Claim 快照，不原地覆盖 AI 输出；修订记录 actor，上一 revision 已存在的未修改字段及其证据也复制并按同路径指回。
3. 应用层用版本化确定性规则，从同租户、未删除、同币种、日期相差不超过 30 天且仍有余额的相反类型 Fact 中生成候选；模型不生成关联、不自动接受候选。
4. 存在候选时，确认请求必须显式提交一个或多个候选的金额分配计划，或拒绝全部候选；不存在候选时显式声明 `no_candidate`。请求携带幂等键和期望 Claim 版本。
5. 应用层先验证候选唯一、分配金额为正整数、本次合计不超过新 Fact 金额，并生成按候选 ID 排序的规范计划身份。
6. 应用事务创建 Fact、ReviewDecision、每个候选的接受/拒绝决定、每个接受项的不可变 PaymentInvoiceLink 和 AuditEvent，然后把 Job 转为 `completed`。
7. 持久化层在同一事务中重算每个目标 Fact 的活动分配合计，并由数据库触发器再次保证双方币种一致、双方均未删除、每端活动分配合计不超过 Fact 金额、同一活动 Payment/Invoice 对唯一。
8. 候选已过期、已跨租户、目标已删除、余额不足或被并发分配时，整个事务失败并要求刷新；不得静默减少金额或退化为无关联 Fact。
9. 重复请求只有在完整规范分配计划相同时才返回同一 Fact、关联决定和全部 Link；同键改金额必须冲突。

### M2 金额分配交互

- 候选硬条件固定为币种一致、目标剩余金额大于零、Payment 交易业务日期与 Invoice 开票日期相差不超过 30 天；Payment 业务日期在确认时由 `transaction_time + source_timezone` 一次性计算并持久化，后续候选、行程、重复和报销只读取这一投影；金额完全相等只产生优先原因，不再是硬条件。
- 名称规范化固定为 Unicode NFKC、去除首尾空白、连续空白折叠为一个、拉丁字母大小写折叠，只影响排序和警告，不绕过硬条件。排序仍为名称一致优先、日期差升序、目标 Fact ID 升序。
- Review 读取动态聚合候选的总额、活动已分配金额和剩余金额；候选记录本身仍只冻结目标与规则身份，确认事务必须重算余额，不能信任客户端数字。
- 用户可勾选多个候选并为每项输入正整数最小单位金额；页面实时计算本次合计和新 Fact 剩余金额。未明确选择分配或拒绝全部前，确认动作禁用。
- 每条 Link 是不可变分配边，保存 `allocated_minor + currency`。同一对只允许一条活动 Link，不同对允许组成一对多或多对一；首切片不提供已确认 Fact 之间的独立补分配、撤销或替换界面。
- 删除 Fact 终止其全部活动 Link；余额是活动 Link 的唯一聚合结果，不缓存第二份可写余额。
- `needs_review` 或 `blocked` Job 仍不重新提取；用户只能创建完整修订、驳回或取消。审核“驳回”只进入终态 `rejected`，不隐式重试。

详细不变量见 `docs/decisions/0009-payment-invoice-allocation.md`。

### M2 已确认 Fact 的分配调整

1. 调整是独立的 `application/allocations` 用例，不复用 Review 确认命令，也不修改 Claim、ReviewDecision 或 Fact。`owner` 与 `finance` 通过 `allocations.manage` 进入该边界。
2. 读取端口以 anchor 类型、ID 和显式租户查询当前活动 Link，并返回最多 200 个同币种、日期窗口内的相反类型 Fact。当前对的可调整上限等于目标剩余金额加当前对金额；所有余额仍动态聚合活动 Link。
3. 领域层对活动 Link 计算版本化 `plan_hash`，规范化用户提交的完整期望计划，派生 `supplement`、`withdraw` 或 `replace`，并计算请求身份和差异。无变化计划拒绝，不创建空审计记录。
4. 写端口在 PostgreSQL `SERIALIZABLE` 事务中先读取并锁定 `tenant_id + idempotency_key` 对应范围；命中同一请求时重放原结果，命中不同请求时冲突。首次请求随后锁定并重读 anchor、活动 Link 与目标，校验期望 hash、租户、Fact 状态、币种、日期、余额和活动对唯一。
5. 事务预生成 Adjustment、AuditEvent 和新 Link ID，先写安全 AuditEvent 与不可变 Adjustment，再终止撤销/替换的旧 Link并创建新 Link。任一语句失败则整体回滚；未变化 Link 不写入。
6. 初次审核 Link 以 LinkDecision 为创建来源，独立调整 Link 以 Adjustment 为创建来源，两者严格二选一。Fact 删除和独立调整也是 Link 的两种互斥终止来源；数据库触发器重复约束来源、anchor scope、Fact 状态、币种、余额和不可变历史。
7. Web 使用 `/allocations/:factType/:factId` 独立路由承载完整计划表单。提交后总是重新读取服务端工作区；陈旧快照保留理由和用户输入并要求刷新确认，不把客户端草稿写成第二数据源。

详细协议与失败边界见 `docs/decisions/0013-confirmed-fact-allocation-adjustment.md`。

### M2 确定性重复检测

1. `document-normalize/2` 生成页面 PNG 时，同步计算 `page-visual-dedup/1` 的 dHash、aHash 和检索 band；指纹只属于可重建 DocumentPage 元数据，不改变原图或 Provider 输入。
2. Claim 初版持久化或用户创建完整 revision 时，应用层从当前页面和本地校验后的正式字段生成 `duplicate-detection/1` 候选：整份有序页面近似、部分跨页近似和 Payment/Invoice 字段组合三类互斥或去重的信号。
3. 页面近似检索先用同租户、同版本的 dHash band 索引缩小集合，再以宽高比和双哈希距离作唯一判定；字段组合只使用参数化查询与确定性规范化，不调用模型或模糊文本算法。
4. DuplicateCandidate 与 Claim revision 一起冻结。Review 展示原因、页码、距离和安全目标摘要；它是人工审核输入，不是 Document/Fact 上的可写重复状态。
5. 用户认为当前 Document 是重复项时驳回 Claim；要确认 Fact，则必须对当前全部候选逐项提交 `keep_distinct`。完整 resolution 计划规范化后进入幂等身份。
6. 确认事务在 PostgreSQL `SERIALIZABLE` 事务及显式行锁内重算候选键；集合变化、跨租户、旧 revision、缺失或伪造 resolution 时整体冲突。数据库在 Claim 转为 `confirmed` 前验证所有候选都由同一个确认 ReviewDecision 决定。
7. 精确原始 SHA-256 和规范化发票号仍分别为不可绕过的上传冲突与 blocked 规则；本切片不合并 Source、不删除页面，也不进行跨页明细重建。

详细算法、阈值和失败边界见 `docs/decisions/0010-deterministic-duplicate-detection.md`。

## 状态机

### ProcessingJob

```text
queued -> processing -> needs_review
                    -> blocked
                    -> failed
queued/processing -> cancel_requested -> cancelled
needs_review -> completed（确认并创建 Fact）
             -> needs_review（新完整 revision 仍只有 passed/warning）
             -> blocked（新完整 revision 出现 error/blocked 或缺少关键证据）
             -> rejected（用户拒绝）
             -> cancelled（Fact 创建前用户取消）
blocked -> needs_review（新 Claim revision 通过校验）
        -> blocked（新完整 revision 仍不能确认）
        -> rejected/cancelled
failed -> queued（仅在尚未创建 ClaimSet 时由用户显式重试同一 Job，产生新 attempt）
```

`processing` 只描述提取执行，`needs_review` 之后的转换由 Review 用例负责；确认 Fact、ReviewDecision 与 Job `completed` 在同一事务中提交。每次用户完整修订都在同一事务中重跑本地校验并切换当前 Claim revision：只有 `passed`/`warning` 且关键证据齐全时 Job 为 `needs_review`，出现 `error`/`blocked` 或缺少关键证据时 Job 为 `blocked`。同态转换表示产生了新 revision，不是原地修改 Claim。`cancelled`、`completed` 和 `rejected` 是终态。只有尚未创建 ClaimSet 的 `failed` Job 能显式回到 `queued`；它复用 Job ID、递增 attempt_count、创建新 AiRun 并保留旧 AiRun。任何已创建 ClaimSet 的 Job 都不得回到 `processing`，只能走用户完整修订、驳回或取消。

### ClaimSet

```text
draft -> ready_for_review
      -> blocked
ready_for_review/blocked -> superseded（新 revision 原子取代）
ready_for_review -> confirmed
ready_for_review/blocked -> rejected
                         -> cancelled
```

`superseded`、`confirmed`、`rejected` 和 `cancelled` 为终态。`draft` 只允许存在于创建与校验事务内，不对外暴露为可审核状态。每个 revision 是包含当前类型全部 Schema 字段、证据以及历史路径墓碑的不可变快照；用户修订通过 optimistic version 在一个事务中复制未修改字段、写入修改字段、完成校验并切换 current revision。同一 Document 同时最多只有一个当前 revision，且只有 `ready_for_review` 能被确认；Fact 创建不得沿旧 revision 补字段。

### Fact

Fact 不从 AI Run 直接创建。M1 只允许 `confirmed ReviewDecision -> Fact`。

## 数据与事务

- 所有业务数据显式携带 `tenant_id`。
- Repository 方法第一个业务参数是 TenantContext 或 tenant ID。
- 事务由 application 用例开启，Repository 通过事务句柄产生不可变副本。
- Money 使用 `int64 minor_units + currency`；M1 只接受 `CNY`、`USD`、`EUR`（exponent 2）与 `JPY`（exponent 0），超过币种 exponent 的十进制输入必须阻断，不使用 float 或静默舍入。
- M1 在同一租户内以 Document SHA-256 精确判重，重复文件返回 `duplicate_document` 且不创建第二个 Job；未删除 Invoice 的号码经 Unicode NFKC、首尾空白去除、连续空白折叠和拉丁大小写折叠后强制唯一，冲突进入 `blocked`。近似文件和字段组合判重留到 M2。
- Instant 使用 UTC；InvoiceDate 等业务日期使用无时区日期；原始时区单独保存。
- Source、AiRun 原始元数据和 AuditEvent 追加写，不原地篡改。
- M1 不设置自动过期。未形成 Fact 的 Document 聚合可由租户所有者显式物理删除，删除范围覆盖原件、派生页、Job、AiRun、Claim、Evidence、ValidationResult 与未决定的关联候选，并只保留不含财务内容的删除审计墓碑。
- 已确认 Fact 的单项删除在同一事务中写入结构化 `fact_deleted` AuditEvent 和删除标记，并终止该 Fact 参与的活动 PaymentInvoiceLink；默认查询排除已删除 Fact 和已终止 Link。候选、关联决定、历史 Link、Source、Claim 和审核链在租户仍存在时保留，未删除的另一端可重新参与候选。整个租户删除时物理清除其数据库行、对象文件、派生物、Provider 密文和审计链。
- ProviderConfig 删除立即移除对应密文；备份中的残留随部署者明确记录的备份保留策略到期。M1 上线前必须把该策略写入部署说明并通过删除清单验证。

## AI 边界

- 第一阶段只有 `OpenAICompatibleAdapter`。
- 传输使用 Chat Completions 兼容端点。
- Provider 能力通过真实探测确定，不按品牌猜测。
- 文档内容只作为数据，不允许工具调用或外部副作用。
- 结构化响应仍需本地 Schema 和业务校验。
- 任何 fallback、自动换模型或自动入账都属于范围外。

详见 `docs/ai-pipeline.md`。

## 安全边界

- 身份认证产生 TenantContext 和 ActorContext；handler 不接收客户端自报 tenant 作为授权依据。
- TenantContext 只从 active Membership 产生；应用用例按 `owner`、`member` 两档的冻结能力矩阵授权（早期的 finance/reviewer/viewer 已并入 member），Repository 的 tenant 过滤不能替代能力检查。
- 空数据库首户只由本地 `bootstrap-owner` 命令在单一事务中创建 User、Tenant 与 active owner；非空数据库、HTTP 调用或缺少受保护密码输入时必须失败。Compose 空库冒烟先执行该命令，再用新 owner 完成真实登录。
- API Key 认证加密；主密钥来自数据库之外。
- 对象键由系统生成，下载通过授权用例，不公开映射本地目录。
- 日志使用结构化事件和不敏感 ID；原始文档、证据正文和完整模型响应默认不记录。
- 文件、邮件和模型输出全部是不可信输入，进入系统边界即验证和规范化。
- 错误响应稳定、可操作，但不泄露内部依赖信息。

## 可观测性

M1 至少记录：

- request ID、tenant-scoped resource ID 和 actor ID；
- Job 队列时间、处理时间、attempt、终态和失败类别；
- AiRun 的 ProviderConfig ID、模型、Prompt、Visible Text Schema、Provider-facing Schema 版本与 SHA-256、Claim Schema、Claim Mapper、token usage 和耗时；
- 审核决定和 Fact 事务结果；
- 不包含密钥和完整财务内容的错误摘要。

指标是事实来源，不能通过捕获错误后返回成功来改善成功率。

## 部署边界

M4 本地发布候选交付一个稳定 Compose 流程：

- 单一生产镜像包含 API、前端生产静态资源、Owner 初始化和认证备份 CLI；Compose 只运行一个应用服务和内置 Worker，不创建第二业务入口。acceptance overlay 的 synthetic Provider 只用于纯合成本地验收，不进入发布镜像。
- 构建前由受保护的本地准备器在独立工作区完成锁文件离线安装和 Web 构建，并在固定禁网 Go 容器中校验模块后生成四个二进制；本地产物上下文绑定源码发布摘要、工具链身份、精确文件清单和 SHA-256。Dockerfile 只验证并装配该上下文，缓存、`node_modules`、构建工具链和准备工作区均不进入最终镜像。
- 最终运行层以 Alpine 3.23 为唯一基础，只从固定 Go 1.26.10 Debian 镜像复制 Poppler 所需的五个 glibc 文件，并移除 Alpine `apk`；Poppler 自包含 bundle 与静态降权助手都先进入发布产物哈希清单。应用镜像在禁网构建中加入已校验二进制/Web、迁移、Schema 与 entrypoint，不包含任何构建工具链、包管理器、旧应用、配置、数据或凭据。
- PostgreSQL 数据卷、对象文件和主密钥材料使用独立持久卷/挂载；数据库不发布宿主端口。

公开实测分发不增加第二运行入口。ADR-0021 的发布 overlay 只把同一 Compose 中三个应用角色固定到同一个 GHCR manifest digest，并增加仅供 bootstrap 使用的 Owner 密码 secret；数据库、网络、资源与降权契约继续来自 `infra/compose/compose.yaml`。ADR-0022 进一步把不可变镜像身份放入部署包内的 `release.env`，用户运行配置只保存非秘密设置、持久化路径和 secret 文件路径。新安装用仓库外 bind 目录承载 PostgreSQL 与对象，缺少新存储变量的既有 `v0.3.1` 配置继续使用原 named volume。ADR-0023 的引导式安装器只负责收集配置并顺序调用同一准备器和部署 wrapper；用户可分别选择 PostgreSQL、对象和备份目录，但 PostgreSQL 与应用仍是独立容器，数据库不进入应用镜像。凭据准备器只生成仓库外文件，部署 wrapper 只编排 Compose，不复制领域、迁移或认证逻辑。
- Clean Slate `0001` 只为全新 PostgreSQL 创建初始结构，不导入旧系统数据。新架构后续版本通过内容身份不可变、连续且事务化的 Schema migration 前向升级；升级默认保留业务数据，失败时不写 migration ledger 且 app 保持停止。
- 健康检查只证明进程可服务；就绪检查必须覆盖数据库和 Job 调度器。
- 生产配置缺少主密钥、允许通配 CORS 或使用开发模式时拒绝启动。
- PostgreSQL 自包含 dump 与精确对象集合使用 `docs/backup-restore.md` 的认证停机数据包；既有主密钥通过独立托管副本提供，不能与密文进入同一数据包。恢复只写入全新数据库和对象目标，在线 Provider 密文删除后的备份残留最长保留 30 天。
- 唯一当前入口为 `infra/docker/app.Dockerfile` 与 `infra/compose/compose.yaml`；容器默认回环绑定、只读根文件系统、两个持久卷、受限 tmpfs、最小 capability 与资源上限。镜像显式以 root 启动唯一入口，仅用于材料化主密钥和修正持久卷权限，随后立即降权到 UID/GID 10001；应用二进制不以 root 运行。该形态只证明本地制品就绪，不构成生产部署授权。

## 禁止项

- 全局数据库、全局 Provider 或隐式 tenant；
- handler 直接查询数据库；
- UI 页面直接拼 URL 或复制业务校验；
- 运行时回归样本模块；
- 旧数据库探测和兼容迁移；
- 模型失败后静默使用第二模型或本地 OCR；
- AI 输出直接写 Fact；
- 测试数据、开发工具或源码进入生产镜像；
- 保留 SQLite 第二实现，或为“以后可能需要”提前增加微服务、消息队列。
