package openaicompatible

import (
	"encoding/json"
	"errors"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

const jsonObjectSchemaInstruction = " The response must be an instance of this Provider-facing JSON Schema; do not return or explain the schema itself: "

func outputContract(mode string, providerSchema any, includeJSONObjectSchema bool) (map[string]any, string, error) {
	switch mode {
	case ports.ProviderOutputModeJSONSchema:
		return map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "bill_visible_text_provider",
				"strict": true,
				"schema": providerSchema,
			},
		}, "", nil
	case ports.ProviderOutputModeJSONObject:
		if !includeJSONObjectSchema {
			// Visible-text extraction has its own exact task contract. JSON Object mode only
			// guarantees JSON syntax; the projected Provider schema remains the
			// mandatory local validation gate without duplicating it in the prompt.
			return map[string]any{"type": "json_object"}, "", nil
		}
		encoded, err := json.Marshal(providerSchema)
		if err != nil {
			return nil, "", err
		}
		return map[string]any{"type": "json_object"}, jsonObjectSchemaInstruction + string(encoded), nil
	default:
		return nil, "", errors.New("unsupported Provider output mode")
	}
}

// applyTemperature 按配置的显式选择决定是否发送 temperature。provider_default
// 不发送，交给锁死了温度的模型自己的默认值；未知值不猜，直接报错。
func applyTemperature(requestBody map[string]any, mode string) error {
	switch mode {
	case ports.ProviderTemperatureZero:
		requestBody["temperature"] = 0
		return nil
	case ports.ProviderTemperatureProviderDefault:
		return nil
	default:
		return errors.New("unsupported Provider temperature mode")
	}
}

// applyThinking 按配置的显式选择发送关闭深度推理的参数。两种写法互不混发：
// 有的接口收到不认识的参数会直接拒绝。
func applyThinking(requestBody map[string]any, mode string) error {
	switch mode {
	case ports.ProviderThinkingProviderDefault:
		return nil
	case ports.ProviderThinkingEnableFalse:
		requestBody["enable_thinking"] = false
		return nil
	case ports.ProviderThinkingTypeDisabled:
		requestBody["thinking"] = map[string]any{"type": "disabled"}
		return nil
	default:
		return errors.New("unsupported Provider thinking mode")
	}
}
