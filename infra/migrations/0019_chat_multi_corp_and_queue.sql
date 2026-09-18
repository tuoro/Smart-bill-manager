-- 钉钉接入多个企业，以及聊天里的排队与补字段。
--
-- 一、一个工作区可以接多个机器人应用。
-- 连接器从「每个工作区一条」改成独立主键。一个企业内部应用只属于一个企业，
-- corp_id 在收到第一条回调时从回调里学到（换 token 的接口不返回它），用于
-- 主动推送时挑对机器人：推给某人的消息必须走他所在企业的那个应用。
-- AppKey 仍全局唯一：同一个应用只能被一个工作区认领。
ALTER TABLE chat_connectors ADD COLUMN id TEXT;
UPDATE chat_connectors SET id = gen_random_uuid()::text;
ALTER TABLE chat_connectors ALTER COLUMN id SET NOT NULL;
ALTER TABLE chat_connectors DROP CONSTRAINT chat_connectors_pkey;
ALTER TABLE chat_connectors ADD CONSTRAINT chat_connectors_pkey PRIMARY KEY (id);
ALTER TABLE chat_connectors ADD COLUMN display_name TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_connectors ADD COLUMN corp_id TEXT;
ALTER TABLE chat_connectors ADD CONSTRAINT chat_connectors_display_name_check
    CHECK (length(display_name) <= 100);
ALTER TABLE chat_connectors ADD CONSTRAINT chat_connectors_corp_id_check
    CHECK (corp_id IS NULL OR length(corp_id) BETWEEN 1 AND 200);
CREATE INDEX chat_connectors_tenant_index ON chat_connectors (tenant_id, platform);

-- 迁移前每个工作区至多一个机器人，存量绑定只可能经由它建立。给它打上标记：它学到
-- 自己属于哪家企业的那一刻，把本工作区企业未知的存量绑定一次性补成这家企业。
-- 只认这一个机器人——同一工作区后来接入的别家企业的机器人，哪怕碰上同名 userid，
-- 也绝不认领存量绑定。换了 AppKey 等于换了应用，标记随之撤销。
ALTER TABLE chat_connectors ADD COLUMN adopts_legacy_identities BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE chat_connectors SET adopts_legacy_identities = TRUE;

-- 二、聊天身份按「企业 + 用户」区分。
-- 钉钉的 userid 只在同一企业内唯一。只按 userid 认人时，接入第二家企业后两边的人
-- 可能撞在一起，单据就会串到别人的工作区。
--
-- 存量绑定建立时只有一个企业可能，但当时没有记下是哪一个，这里写成空串表示
-- 「企业未知」。迁移前的那个机器人学到企业时一次性补齐（见上文标记），不需要
-- 重新绑定；在此之前它们只接受那个机器人推送。
--
-- 每个成员在一个平台上仍只绑一个账号（chat_identities_one_account_per_member
-- 不变）：同一个人同时用两家企业的钉钉很少见，放开它就得为每份单据另记投递
-- 账号，代价远大于收益。
ALTER TABLE chat_sessions DROP CONSTRAINT chat_sessions_platform_external_user_id_fkey;
ALTER TABLE chat_identities ADD COLUMN corp_id TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_identities DROP CONSTRAINT chat_identities_pkey;
ALTER TABLE chat_identities ADD CONSTRAINT chat_identities_pkey
    PRIMARY KEY (platform, corp_id, external_user_id);
ALTER TABLE chat_identities ADD CONSTRAINT chat_identities_corp_id_check
    CHECK (length(corp_id) <= 200);

-- 三、会话跟着身份改主键；补齐企业时级联更新。
-- 另加两样东西：排队的单据，以及补字段时的两个新步骤。
ALTER TABLE chat_sessions ADD COLUMN corp_id TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_sessions DROP CONSTRAINT chat_sessions_pkey;
ALTER TABLE chat_sessions ADD CONSTRAINT chat_sessions_pkey
    PRIMARY KEY (platform, corp_id, external_user_id);
ALTER TABLE chat_sessions ADD CONSTRAINT chat_sessions_identity_fkey
    FOREIGN KEY (platform, corp_id, external_user_id)
    REFERENCES chat_identities(platform, corp_id, external_user_id)
    ON UPDATE CASCADE ON DELETE CASCADE;

-- 对话进行中又识别完的单据排在这里，当前这份处理完就自动推下一份，不再抢占
-- 正在进行的对话。它只是对话状态：会话超时被清掉时队列随之消失，排着的单据
-- 仍在网页待审核队列里，也能在聊天里回「继续」找回。
ALTER TABLE chat_sessions ADD COLUMN queued_job_ids JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE chat_sessions ADD CONSTRAINT chat_sessions_queue_array_check
    CHECK (jsonb_typeof(queued_job_ids) = 'array');

ALTER TABLE chat_sessions DROP CONSTRAINT chat_sessions_state_check;
ALTER TABLE chat_sessions ADD CONSTRAINT chat_sessions_state_check CHECK (state IN (
    'awaiting_decision',
    'awaiting_field_value',
    -- 补 AI 没识别出来的字段：值给了之后，还要票面上的原文和所在页码作为证据。
    'awaiting_evidence_quote',
    'awaiting_evidence_page',
    'awaiting_duplicate',
    'awaiting_candidates',
    'awaiting_allocation_amount'
));

-- 提醒与超时改按最后一次互动计算：正在一问一答的人不该在第 30 分钟被收走。
DROP INDEX chat_sessions_started_idx;
CREATE INDEX chat_sessions_updated_idx ON chat_sessions (updated_at);
