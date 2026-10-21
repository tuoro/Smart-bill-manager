-- 采样温度改为每组 AI 配置显式选择。
--
-- 识别请求一直固定发送 temperature = 0，让同一张单据每次抄出来的原文尽量一致。
-- 但有的模型锁死了温度（例如 Kimi 现行的看图模型只接受 1.0 或 0.6），传 0 会被
-- 直接拒绝，能力检测永远过不去。这类模型需要干脆不发送 temperature，交给模型自己
-- 的默认值。
--
-- zero：发送 temperature = 0，即此前一直的行为，存量配置全部保持这一项。
-- provider_default：不发送 temperature。
-- 这是管理员的显式选择，系统不会在被拒绝后自动换一种再试。

ALTER TABLE provider_configs ADD COLUMN temperature_mode TEXT NOT NULL DEFAULT 'zero'
    CONSTRAINT provider_configs_temperature_mode_check CHECK (temperature_mode IN ('zero', 'provider_default'));
