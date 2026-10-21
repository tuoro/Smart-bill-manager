-- 深度推理（思考模式）改为每组 AI 配置显式选择。
--
-- 识别只需要照抄票面原文，深度推理只会更慢：评测里千问开思考后平均耗时从
-- 7.5 秒涨到 19 秒，完成率与完整契约反而下降。但不少模型默认开着它（例如
-- 阿里云百炼的 qwen3.8-flash、Kimi 的 kimi-k2.6），而关闭它没有统一参数：
--
-- enable_thinking_false：发送 "enable_thinking": false（阿里云百炼等）。
-- thinking_type_disabled：发送 "thinking": {"type": "disabled"}（Kimi、智谱等）。
-- provider_default：什么都不发，交给模型自己的默认值。
--
-- 存的是发哪个参数，不是哪家供应商；适配器不按品牌分支。存量配置一律记为
-- provider_default，与此前发出的请求完全相同，已通过的检测仍然有效。

ALTER TABLE provider_configs ADD COLUMN thinking_mode TEXT NOT NULL DEFAULT 'provider_default'
    CONSTRAINT provider_configs_thinking_mode_check
    CHECK (thinking_mode IN ('provider_default', 'enable_thinking_false', 'thinking_type_disabled'));
