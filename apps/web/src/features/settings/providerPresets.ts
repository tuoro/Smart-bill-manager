import type { ProviderConfig } from '../../data/client'

// 填写建议，不是规则：按接口地址给采样温度和深度推理预选一个能用的值。
// 存进配置、发给模型的永远是表单上显式选中的那一项；后端与适配器不认品牌，
// 管理员随时可以改，检测会如实说出供应商是否接受。
//
// 只收录在官方文档里核实过参数写法的供应商。没收录的一律「由模型决定」：
// 猜错参数名，检测会直接失败。
export interface ProviderSampling {
  temperature_mode: ProviderConfig['temperature_mode']
  thinking_mode: ProviderConfig['thinking_mode']
}

export const defaultSampling: ProviderSampling = {
  temperature_mode: 'zero',
  thinking_mode: 'provider_default',
}

const presets: { matches: (host: string) => boolean; sampling: ProviderSampling }[] = [
  {
    // 阿里云百炼：千问混合思考模型（如 qwen3.8-flash）默认开启思考，
    // 用 enable_thinking=false 关闭；温度 0 可用。
    matches: (host) => host === 'aliyuncs.com' || host.endsWith('.aliyuncs.com'),
    sampling: { temperature_mode: 'zero', thinking_mode: 'enable_thinking_false' },
  },
  {
    // Kimi：看图模型锁死温度，传 0 会报错；kimi-k2.6 用 thinking.type=disabled 关闭思考。
    matches: (host) => host === 'api.moonshot.cn' || host === 'api.moonshot.ai',
    sampling: { temperature_mode: 'provider_default', thinking_mode: 'thinking_type_disabled' },
  },
]

export function suggestSampling(baseUrl: string): ProviderSampling {
  let host: string
  try {
    host = new URL(baseUrl.trim()).hostname.toLowerCase()
  } catch {
    return defaultSampling
  }
  return presets.find((preset) => preset.matches(host))?.sampling ?? defaultSampling
}
