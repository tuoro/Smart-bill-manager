# ADR-0044：邮件摄取兼容性与失败隔离

状态：已接受
日期：2026-12-09

## 背景

[ADR-0014](0014-connector-neutral-email-archive.md) 冻结了连接器中立的邮箱 Source、不可变原始邮件/附件和唯一 Document/Job 链路，[ADR-0040](0040-member-owned-imap-mailboxes.md) 让每个成员接入自己的 IMAP 邮箱。真实收票随后暴露出一组彼此相关的兼容性问题：国内开票平台把 PDF 声明成 `application/octet-stream`；GBK/GB2312/Big5 头和 RFC 2231 参数无法解码；单个坏附件会让整封邮件 `blocked`；HTML 正文通过 `cid:` 引用的 logo 被送进识别队列；网易等服务器要求第三方客户端在登录后发送 RFC 2971 `ID`。

这些问题的共同点是：不可信的邮件声明和编码不应扩大识别或失败范围。本文在不改变 `Source -> Claim -> Fact`、不可变归档、签名/页数/租户边界和人工审核链路的前提下，收窄单附件失败范围，并补齐邮件头、内嵌资源和 IMAP 握手的兼容规则。

## 决策

### 1. 泛型二进制声明按安全文件名扩展名推断有效 MIME

- 只有以下声明算“泛型二进制”：`application/octet-stream`、`binary/octet-stream`、`application/x-download`、`application/download`、`application/force-download`。
- 仅当声明属于该集合时，按规范化后的安全文件名扩展名推断候选类型：`.pdf` → `application/pdf`，`.jpg`/`.jpeg` → `image/jpeg`，`.png` → `image/png`，`.webp` → `image/webp`；扩展名比较不区分大小写。没有扩展名或其他扩展名仍按不支持处理。
- 推断只提供候选类型，不跳过、不放宽既有 Inspector 的签名、扩展名、PDF 页数和加密检查。内容与候选类型不一致时仍是 `archived_only`，保留既有 `document_signature_mismatch` 等原因码；明确声明的非泛型类型（如 `text/plain`、`application/zip`）即使文件名为 `.pdf` 也不改判。
- `email_attachments.declared_mime` 保留邮件里的原始声明，审计如实。邮件来源的 `documents.declared_mime` 存经签名核验的有效类型，因此该列对邮件来源 Document 的含义是“已核验的有效类型”，不再等同于发件人的逐字声明；逐字声明仍可从附件记录和不可变 `.eml` 复原。
- 这样做是因为 `documents` 的 CHECK 约束要求 `declared_mime = detected_mime`，且两者只能取 JPEG、PNG、WebP、PDF 四种支持类型；`application/octet-stream` 不可能写入 `documents`。不新增迁移、不修改字段含义之外的约束。
- 泛型声明加上受支持扩展名、但内容超过 20 MiB 时，原因码由 `unsupported_attachment_type` 变为更准确的 `attachment_too_large_for_processing`；状态仍是 `archived_only`，不创建 Document/Job。

### 2. 邮件头字符集解码

- RFC 2047 编码词通过 `golang.org/x/text/encoding/htmlindex` 的 WHATWG 标签表解码，覆盖 GBK、GB2312（映射到 GBK）、GB18030、Big5、Shift_JIS、EUC-KR、ISO-2022-JP 和 Windows-125x；相邻的不同字符集编码词一并处理。
- RFC 2231 的 `filename*`/`name*` 由解析器从原始头补回标准库丢掉或只拼出部分字节的参数：支持单段、扩展续行和普通续行，支持 `charset'language'percent-encoded`，只在字符集不是标准库已支持的 UTF-8/US-ASCII 时覆盖；大小写参数名和百分号解码都按 RFC 处理。标准库已正确解码的值不被覆盖。
- 未编码的原始 8 位头只在整段值不是合法 UTF-8 时按 GB18030 尝试解码。GB18030 是 GBK/GB2312 的超集，这是面向中文旧客户端的启发式，不是通用字符集探测：合法 UTF-8 不会被重新解释；混合 Latin-1 或“合法 UTF-8 + 杂散高位字节”可能被整体按 GB18030 解读，属于已知边界。
- RFC 2047 的未知字符集、非法字节和解码失败保留原值；RFC 2231 恢复失败时保留标准库既有结果（可能为空或部分参数），两种情况都不新增阻断。解码后的值仍走既有 `safeHeader` 的 NFKC、长度上限和控制字符剔除；解码产生的控制字符同样被剔除。U+FFFD 兜底一律视为解码失败。

### 3. 单附件失败隔离

- 新增 `attachment_decode_failed`：坏 base64、未知 `Content-Transfer-Encoding`、读取/解码错误只影响该附件。新增 `attachment_header_invalid`：叶子 part 的 Content-Type/Content-Disposition 解析失败但能判定为附件时，只影响该附件。
- 判定“是附件”采用保守规则：`Content-Disposition` 第一个 token 是 `attachment`，或原始 Content-Type/Content-Disposition 中出现 `filename`/`name` 参数（含 `filename*`/`name*`）。命中则用既有安全替代名 `附件-NNN` 记 `archived_only`；判断不出是附件的叶子正文头失败直接跳过，不阻断整封。
- 失败附件内容为空、`size_bytes = 0`、`storage_key` 为空、`document_id` 为空，原因码是上述专用值；它不会与 `empty_attachment` 混淆，也不进入 Inspector 或生成 Document/Job。原始 `.eml` 仍完整归档，用户可下载原件。头部完全无法解析时，附件声明的安全兜底是 `application/octet-stream`，由 `attachment_header_invalid` 标明它不是发件人的有效声明。
- multipart 容器的 Content-Type 解析失败（包括裸 `multipart` 等缺 subtype 的声明）、容器缺少 boundary、以及 MIME 深度/part/附件结构上限仍拦下整封；结构错误不会留下部分附件。被拦下的邮件保留已经安全解析的主题、发件人和日期，便于在列表里识别。
- 失败附件仍计入 50 个附件的结构额度；第 51 个附件仍使整封 `blocked`。

### 4. 正文内嵌资源

- 一个叶子 part 同时满足以下三条才视为正文内嵌资源：直接父容器是 `multipart/related`；带有非空 `Content-ID`；`Content-Disposition` 没有显式写成 `attachment`（可以是 `inline` 或没有该头）。判断只看直接父容器，多层嵌套不会因为祖先容器是 `multipart/related` 而误判。
- 内嵌资源记为 `inline_image`，照常保存内容（`storage_key` 和 `size_bytes` 非空，可单独下载），状态是 `archived_only`，不进入 Inspector、不生成 Document/Job。规则覆盖任何资源而不只是图片；原因码保留 `inline_image` 作为稳定名称。
- 显式 `Content-Disposition: attachment`、没有 Content-ID、或不在 `multipart/related` 下的 inline 具名图片仍按普通附件处理。内嵌资源仍计入 50 个附件额度。
- 业务取舍：正文内嵌的发票截图/PDF 如果满足上述条件，不再自动识别；当前没有“重新送识别”的 API 或 UI，只能下载后手工重新上传。这是为避免 logo、二维码和横幅进入审核队列而接受的行为。
- 没有名字的 CID 资源不产生附件记录：现有附件定义仍要求具名或显式 attachment disposition，这类资源只保留在原始 `.eml` 中。这避免把 HTML 正文 part 本身误当附件。

### 5. IMAP 登录后的 ID

- 登录成功后显式请求一次 `CAPABILITY`，再根据返回的能力决定是否发送 RFC 2971 `ID`。原因：go-imap v2 在登录响应完成后才异步清空并重新请求能力，直接读取缓存存在竞态，可能拿到登录前不含 `ID` 的列表；显式命令保证看到的是登录后的能力。只有服务器声明 `ID` 才发送。
- ID 内容只表明客户端身份：`name=smart-bill-manager`、`version=1`。不包含用户、租户、邮箱地址、主机、端口、部署或环境信息；版本是协议常量，不引入构建参数。
- ID 的 BAD/NO 响应直接忽略；ID 等待有界，超时后继续打开收件箱。ID 响应内容不写日志、不参与任何业务判断。真正的连接级故障仍会由后续 SELECT/EXAMINE 报告。
- SELECT/EXAMINE 的 NO 文本命中 `Unsafe Login` 或网易客服标记时，映射为 `ErrMailboxUnsafeLogin` 的安全提示，不把服务器原文带进错误；提示说明 IMAP/授权码以及已使用授权码时的重试/服务商路径。其他 SELECT 错误仍按既有 `ErrUnreachable` 处理，本轮不改变其日志行为。

## 后果

- 同一封邮件中的合法附件不再因为另一个附件损坏而丢失；被拦下的邮件仍能在列表中显示安全主题和来源，便于用户判断。
- 邮件来源 Document 的 `declared_mime` 语义发生偏移；审计所需的逐字声明保留在 `email_attachments.declared_mime` 和原始 `.eml` 中。
- 正文内嵌资源不再自动识别，减少无效模型调用和审核噪音，但用户需要下载内嵌票据后手工上传；没有名字的 CID 资源不单独归档。
- 未改变数据库结构、50 个附件/20 MiB 限额、唯一 Document/Job 链路和人工审核边界，不需要迁移。

## 非目标与未解决

- 未与真实网易 163/126 等邮箱做外部联调；脚本服务器只验证协议行为。
- 截断的 multipart 流维持现状；本轮不改变其处理。
- 非 Unsafe Login 的 SELECT 错误仍可能把服务器原文带进错误和既有日志；这是既有行为，未在本文修改。
- 作为附件转发的 `.eml`、正文里的下载链接、ZIP、OFD/XML、HTML 正文语义、自动创建 Fact，以及内嵌资源的“重新送识别”入口仍是非目标。
- 没有名字的 CID 资源不入库；不为此扩展附件定义。
- 真实邮箱大规模联调、正式模型质量和生产部署仍按各自门禁处理。

## 验证

以下测试与关键不变量矩阵条目共同覆盖本 ADR；矩阵名称以 `tests/critical-invariants.tsv` 为准。

- 泛型 MIME：`TestEmailArchiveInfersGenericBinaryMIMEByExtension`、`TestEffectiveAttachmentMIMEResolution`、`TestAttachmentMIMEByExtensionOnlyMapsProcessableTypes`；矩阵 `email-archive-generic-binary-mime`。
- 头字符集：`TestParserDecodesNonUTF8Headers`（编码词、相邻字符集、RFC 2231 单段/续行、原始 8 位、UTF-8 回归、未知字符集、控制字符、长度、NFKC）、`TestEmailArchiveDecodesRFC2231GBKAttachmentName`；矩阵 `email-mime-charset-decoding`、`email-archive-charset-decoding`。
- 单附件失败隔离：`TestParserIsolatesAttachmentFailures`、`TestEmailArchiveIsolatesAttachmentFailures`、`TestEmailArchiveBlocksAttachmentLimitAndKeepsHeaders`、`TestEmailArchiveBlockedMessageKeepsSafeHeaders`、`TestParserBlocksInvalidAndBoundedMIMEWithoutPartialAttachments`；矩阵 `email-mime-attachment-failure-isolation`、`email-archive-attachment-failure-isolation`、`email-archive-attachment-limit-blocked`、`email-archive-blocked-safe-headers`、`email-mime-structural-limit`。
- 正文内嵌资源：`TestParserMarksInlineRelatedResources`、`TestEmailArchiveArchivesInlineRelatedResources`；矩阵 `email-mime-inline-related-resources`、`email-archive-inline-related-resources`；Web `attachmentReasonLabels` 与 `model.test.ts` 覆盖 `inline_image` 文案。
- IMAP ID：`TestProbeAndFetchNewSendIDAfterLogin`、`TestProbeSkipsIDWhenNotAdvertised`、`TestIDFailureDoesNotAffectSelect`、`TestIDTimeoutDoesNotBlockSelect`、`TestNonUnsafeSelectFailureStaysUnreachable`、`TestUnsafeLoginSelectErrorStaysSafe`、`TestSafeMessageExplainsUnsafeLogin`；矩阵 `imap-id-after-login`、`imap-id-optional`、`imap-id-failure-nonfatal`、`imap-id-timeout-nonfatal`、`imap-unsafe-login-safe-message`、`imap-unsafe-login-user-message`。
- 既有 `TestEmailArchiveLifecyclePreservesSourceAndDocumentBoundaries` 继续覆盖混合附件的逐项隔离、Document 复用、不可变归档和审核边界。

验证要求：`go test ./...`（带 PostgreSQL）、`go vet ./...`、`tools/check-critical-invariants.sh`、`tools/check-go-coverage.sh` 和 Web `npm run check` 通过；测试只使用纯合成 RFC 822/MIME 数据和 `.invalid` 地址。
