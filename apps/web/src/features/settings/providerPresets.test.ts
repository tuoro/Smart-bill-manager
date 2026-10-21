import { describe, expect, it } from 'vitest'
import { defaultSampling, suggestSampling } from './providerPresets'

describe('suggestSampling', () => {
  it('阿里云百炼关闭思考、保留温度 0', () => {
    for (const url of [
      'https://dashscope.aliyuncs.com/compatible-mode/v1',
      'https://ws-abc.cn-beijing.maas.aliyuncs.com/compatible-mode/v1',
    ]) {
      expect(suggestSampling(url)).toEqual({
        temperature_mode: 'zero',
        thinking_mode: 'enable_thinking_false',
      })
    }
  })

  it('Kimi 不发温度、用 thinking.type 关闭思考，国内站与国际站相同', () => {
    for (const url of ['https://api.moonshot.cn/v1', 'https://API.MOONSHOT.AI/v1/']) {
      expect(suggestSampling(url)).toEqual({
        temperature_mode: 'provider_default',
        thinking_mode: 'thinking_type_disabled',
      })
    }
  })

  it('没核实过的地址、仿冒域名和填到一半的地址都退回默认，不猜参数', () => {
    for (const url of [
      'https://open.bigmodel.cn/api/paas/v4',
      'https://api.openai.com/v1',
      'https://aliyuncs.com.attacker.example/v1',
      'https://notaliyuncs.com/v1',
      'https://api.moonshot.cn.example/v1',
      'https://api.kimi.com/v1',
      'https://api.moon',
      '',
    ]) {
      expect(suggestSampling(url)).toEqual(defaultSampling)
    }
  })
})
