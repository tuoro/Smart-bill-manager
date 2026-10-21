# ADR-0042：采样温度与深度推理改为显式配置，能力检测说出供应商的拒绝原因

状态：已接受
日期：2026-10-22

## 背景

用户反馈用 Kimi 官方模型「连不上」。实际原因不在网络：识别与能力检测一直固定发送 `temperature: 0`，而 Kimi 现行全部看图模型都锁死了温度——`kimi-k3`、`kimi-k2.7-code` 只能是 1.0，`kimi-k2.6` 开思考 1.0、关思考 0.6，官方说明「传入其他值会报错」，并建议这类参数不要手动传（[模型参数配置差异](https://platform.kimi.com/docs/api/models-overview)）。所以无论怎么填 Key 和地址，检测都过不去。

这个问题之所以表现成「连不上」，是因为检测失败时供应商返回的错误正文被整体丢弃，除认证、限流和 5xx 外一律显示「Provider 拒绝了能力检测请求」。地址写错导致的 404、温度被拒导致的 400、模型不支持图片，在页面上完全一样；网络失败同样只有一句「网络连接失败」，分不出是域名、证书、代理还是端口。

排查时还发现：很多模型默认开着深度推理，而识别只需要照抄票面原文。阿里云百炼的 `qwen3.8-flash` 官方标注为「混合思考模式，默认开启思考模式」（[深度思考](https://help.aliyun.com/zh/model-studio/deep-thinking)），我们的请求从没关过它；`kimi-k2.6` 同样默认开启。评测里千问开思考后平均耗时从 7.54 秒涨到 18.95 秒，完成率与完整契约反而下降（`docs/m1-evidence.md`）。关闭它没有统一参数：百炼用 `enable_thinking: false`，Kimi 与智谱用 `thinking: {"type": "disabled"}`，OpenAI 这类接口收到不认识的参数会直接拒绝。

## 决策

**采样温度成为 ProviderConfig 的显式连接参数** `temperature_mode`：

- `zero`：发送 `temperature: 0`。这是此前一直的行为，迁移 `0020` 把存量配置全部设为它，接口省略时也按它。
- `provider_default`：不发送 `temperature`，交给模型自己的默认值。用于锁死温度的模型。

**深度推理成为显式连接参数** `thinking_mode`，存的是发哪个参数，而不是哪家供应商：

- `enable_thinking_false`：发送 `enable_thinking: false`。
- `thinking_type_disabled`：发送 `thinking: {"type": "disabled"}`。
- `provider_default`：两个都不发。迁移 `0021` 把存量配置全部设为它，与此前发出的请求完全相同，已通过的检测仍然有效；接口省略时也按它。

两种写法绝不混发。两项都与输出模式同等对待：参与安全指纹，修改后检测归零、配置停用、版本递增；检测与识别按同一组设置发请求；不认识的值拒收。

**网页表单按接口地址预选这两项**，这是填写建议，不是规则：

| 接口地址 | 采样温度 | 深度推理 |
|---|---|---|
| `*.aliyuncs.com`（阿里云百炼） | 0 | `enable_thinking_false` |
| `api.moonshot.cn`、`api.moonshot.ai`（Kimi） | `provider_default` | `thinking_type_disabled` |
| 其他 | 0 | `provider_default` |

只收录在官方文档里核实过参数写法的供应商；没收录的不猜，猜错参数名检测会直接失败。智谱的看图模型 `glm-5.3-flash` 只能思考、传关闭会报错，所以不预选关闭。管理员亲手选过之后不再随地址改动；编辑已有配置时回填它自己存的值。存进配置、发给模型的永远是表单上显式选中的值，HTTP 接口与适配器不按 Base URL 推断任何东西。

**能力检测失败时说出具体原因**：

- 供应商拒绝时显示 HTTP 状态码，并附上供应商错误体里的说明（只认 OpenAI 兼容的 `error.message`、字符串形式的 `error` 和顶层 `message`）。说明会抹掉其中出现的 API Key、去掉控制字符、截断到 200 字。
- 401/403 只显示状态码，不附原文：有的供应商会在认证错误里回显部分密钥。
- 网络失败区分域名解析、TLS 证书、代理、对方拒绝连接和连接超时，其余仍只说「网络连接失败」，不展示底层错误原文。

只对能力检测这样做。检测结果只给有 `providers.manage` 权限的人看；识别失败的提示面向所有处理单据的成员，保持不变。

## 不采用的做法

- **在适配器里按供应商品牌写特判**（识别出 `api.moonshot.cn` 就不发温度）：违反「唯一 Adapter、禁止供应商名称分支」。预选只发生在网页表单，结果以显式值存下，适配器只认这个值。
- **被拒后自动换一种参数重试**：属于隐藏降级，同一配置在不同时刻发出不同请求，AiRun 的可复现性随之丧失。系统只如实报告拒绝原因，由管理员显式改选。
- **关闭深度推理时两种参数一起发**：对不认识参数就报错的接口，一个默认值就让检测失败；而 Kimi、百炼是否容忍对方的参数，官方都没写。
- **一律不发温度**：会改变千问、智谱等现有配置的采样行为，既有评测证据全部失效。
- **迁移时直接把存量配置改成关闭深度推理**：已通过的检测证明的是旧请求，改了就得作废检测、停用配置，识别会中断。由管理员编辑后重新检测。

## 已知边界

- 没有用真实 Kimi Key 调用过。温度锁定与 `thinking.type` 写法来自 Kimi 官方文档；具体的报错文本与状态码官方未写明，测试使用合成的错误体。
- `kimi-k3`、`kimi-k2.7-code`、`glm-5.3` 这类只能思考的模型关不掉推理，选「关闭」检测会被拒绝，需要改选「由模型决定」。`kimi-k3` 默认最深一档推理，单次请求 60 秒超时不变，识别可能超时；推荐 Kimi 用户用 `kimi-k2.6`。
- 预选表只覆盖两家，供应商改参数写法时需要同步更新 `apps/web/src/features/settings/providerPresets.ts`；预选错了的后果是检测失败并显示原因，不会悄悄发出错误请求。
- 供应商原文由供应商决定，可能是英文，也可能为空；为空时只显示状态码。

## 验证

- `TestDetectorSendsTemperatureOnlyWhenConfigured`、`TestBillExtractionOmitsTemperatureWhenProviderDecides`：`provider_default` 时请求里没有 `temperature`，`zero` 时为 0，两者请求哈希不同。
- `TestDetectorSendsOnlyTheConfiguredThinkingParameter`、`TestBillExtractionSendsOnlyTheConfiguredThinkingParameter`：三种深度推理设置各只发自己那一个参数，请求哈希各不相同。
- `TestWorkerPassesTheConfiguredSamplingSettingsToTheModelCall`：Worker 把库里的两项设置原样交给模型调用。
- `TestProviderTemperatureModeIsExplicitAndResetsDetection`、`TestProviderThinkingModeIsExplicitAndResetsDetection`：省略取默认、未知值 400、修改后检测归零、指纹变化并落库。
- `TestDetectorShowsTheProvidersOwnRejectionReason`、`TestDetectorNamesTheNetworkLayerThatFailed`、`TestDetectorReportsUntrustedCertificate`：拒绝原因与网络环节可见，密钥不外泄，认证失败不带原文。
- `providerPresets.test.ts`：预选只认核实过的主机，仿冒域名与半截地址不匹配。
