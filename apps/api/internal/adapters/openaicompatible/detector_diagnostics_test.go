package openaicompatible

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

func detectionCredentials(temperatureMode string) ports.ProviderCredentials {
	return ports.ProviderCredentials{
		BaseURL:         "https://provider.example.test/v1",
		APIKey:          []byte("sk-synthetic-secret-0001"),
		Model:           "synthetic-model",
		OutputMode:      ports.ProviderOutputModeJSONSchema,
		TemperatureMode: temperatureMode,
		ThinkingMode:    ports.ProviderThinkingProviderDefault,
	}
}

func respond(status int, body string) roundTripFunc {
	return func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	}
}

const passingProbe = `{"choices":[{"message":{"content":"{\"schema_version\":\"bill-visible-text/2\",\"document_type\":\"unknown\",\"payment\":null,\"invoice\":null,\"trip\":null}"}}]}`

// 锁死温度的模型（例如 Kimi 现行看图模型）收到 temperature 就报错。选了
// provider_default 的配置，检测请求里根本不能出现这个字段；选 zero 的照旧发 0。
func TestDetectorSendsTemperatureOnlyWhenConfigured(t *testing.T) {
	t.Parallel()

	for mode, want := range map[string]any{
		ports.ProviderTemperatureZero:            float64(0),
		ports.ProviderTemperatureProviderDefault: nil,
	} {
		detector := testDetector(t)
		var seen map[string]any
		detector.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if err := json.NewDecoder(request.Body).Decode(&seen); err != nil {
				t.Error(err)
			}
			return respond(http.StatusOK, passingProbe)(request)
		})}
		result := detector.DetectCapabilities(context.Background(), detectionCredentials(mode))
		if !result.Passed {
			t.Fatalf("%s: detection failed: %s", mode, result.SafeMessage)
		}
		got, present := seen["temperature"]
		if want == nil && present {
			t.Fatalf("%s: temperature sent as %#v, want the field absent", mode, got)
		}
		if want != nil && got != want {
			t.Fatalf("%s: temperature = %#v, want %#v", mode, got, want)
		}
	}
}

// 不认识的温度设置不猜成任何一种，检测直接失败、也不发请求。
func TestDetectorRefusesUnknownTemperatureMode(t *testing.T) {
	t.Parallel()

	detector := testDetector(t)
	detector.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a request was sent with an unknown temperature mode")
		return nil, errors.New("unexpected request")
	})}
	result := detector.DetectCapabilities(context.Background(), detectionCredentials("auto"))
	if result.Passed || result.SafeMessage != "Provider 采样温度设置无效" {
		t.Fatalf("result = %#v", result)
	}
}

// 关闭深度推理没有统一参数：配置存的是发哪一个，检测请求就只发那一个，两种
// 写法绝不混发（有的接口收到不认识的参数会直接拒绝）；provider_default 两个都不发。
func TestDetectorSendsOnlyTheConfiguredThinkingParameter(t *testing.T) {
	t.Parallel()

	for mode, want := range map[string]map[string]any{
		ports.ProviderThinkingProviderDefault: {},
		ports.ProviderThinkingEnableFalse:     {"enable_thinking": false},
		ports.ProviderThinkingTypeDisabled:    {"thinking": map[string]any{"type": "disabled"}},
	} {
		detector := testDetector(t)
		var seen map[string]any
		detector.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if err := json.NewDecoder(request.Body).Decode(&seen); err != nil {
				t.Error(err)
			}
			return respond(http.StatusOK, passingProbe)(request)
		})}
		credentials := detectionCredentials(ports.ProviderTemperatureZero)
		credentials.ThinkingMode = mode
		if result := detector.DetectCapabilities(context.Background(), credentials); !result.Passed {
			t.Fatalf("%s: detection failed: %s", mode, result.SafeMessage)
		}
		got := map[string]any{}
		for _, key := range []string{"enable_thinking", "thinking"} {
			if value, present := seen[key]; present {
				got[key] = value
			}
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s: thinking parameters = %s, want %s", mode, gotJSON, wantJSON)
		}
	}
}

func TestDetectorRefusesUnknownThinkingMode(t *testing.T) {
	t.Parallel()

	detector := testDetector(t)
	detector.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a request was sent with an unknown thinking mode")
		return nil, errors.New("unexpected request")
	})}
	credentials := detectionCredentials(ports.ProviderTemperatureZero)
	credentials.ThinkingMode = "kimi"
	result := detector.DetectCapabilities(context.Background(), credentials)
	if result.Passed || result.SafeMessage != "Provider 深度推理设置无效" {
		t.Fatalf("result = %#v", result)
	}
}

// 供应商拒绝检测请求时，管理员要能看到 HTTP 状态和供应商自己的说明，才分得清
// 是地址写错、温度被拒还是余额不足。说明里如果回显了密钥要抹掉，过长要截断。
func TestDetectorShowsTheProvidersOwnRejectionReason(t *testing.T) {
	t.Parallel()

	key := detectionCredentials(ports.ProviderTemperatureZero).APIKey
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name: "invalid temperature", status: http.StatusBadRequest,
			body: `{"error":{"message":"invalid temperature: only 1 is allowed for this model","type":"invalid_request_error"}}`,
			want: "Provider 拒绝了能力检测请求（HTTP 400）：invalid temperature: only 1 is allowed for this model",
		},
		{
			name: "wrong path", status: http.StatusNotFound, body: `404 page not found`,
			want: "Provider 拒绝了能力检测请求（HTTP 404）",
		},
		{
			name: "plain error string", status: http.StatusBadRequest, body: `{"error":"model not found"}`,
			want: "Provider 拒绝了能力检测请求（HTTP 400）：model not found",
		},
		{
			name: "top level message", status: http.StatusUnprocessableEntity, body: `{"message":"image input is not supported"}`,
			want: "Provider 拒绝了能力检测请求（HTTP 422）：image input is not supported",
		},
		{
			name: "out of balance", status: http.StatusTooManyRequests,
			body: `{"error":{"message":"Your account is suspended,\n please check your plan and billing details"}}`,
			want: "Provider 当前限流（HTTP 429）：Your account is suspended, please check your plan and billing details",
		},
		{
			name: "upstream down", status: http.StatusBadGateway, body: `{"error":{"message":"upstream overloaded"}}`,
			want: "Provider 服务暂时不可用（HTTP 502）：upstream overloaded",
		},
		{
			name: "echoed key is masked", status: http.StatusBadRequest,
			body: `{"error":{"message":"bad request for key ` + string(key) + `"}}`,
			want: "Provider 拒绝了能力检测请求（HTTP 400）：bad request for key ***",
		},
		{
			// 认证失败时有的供应商会回显部分密钥，原文一律不带。
			name: "auth failure carries no provider text", status: http.StatusUnauthorized,
			body: `{"error":{"message":"Incorrect API key provided: sk-synth****0001"}}`,
			want: "Provider 认证失败（HTTP 401）",
		},
		{
			name: "forbidden carries no provider text", status: http.StatusForbidden,
			body: `{"error":{"message":"key sk-synthetic-secret-0001 lacks access"}}`,
			want: "Provider 认证失败（HTTP 403）",
		},
	}
	for _, tc := range cases {
		detector := testDetector(t)
		detector.client = &http.Client{Transport: respond(tc.status, tc.body)}
		result := detector.DetectCapabilities(context.Background(), detectionCredentials(ports.ProviderTemperatureZero))
		if result.Passed || result.SafeMessage != tc.want {
			t.Errorf("%s: message = %q, want %q", tc.name, result.SafeMessage, tc.want)
		}
		if strings.Contains(result.SafeMessage, string(key)) {
			t.Errorf("%s: message leaked the API key: %q", tc.name, result.SafeMessage)
		}
	}
}

func TestProviderErrorTextIsBoundedAndSingleLine(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("很长的说明", 100)
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"message": "第一行\n\t第二行\x00" + long}})
	text := providerErrorText(body, nil)
	if strings.ContainsAny(text, "\n\t\x00") {
		t.Fatalf("control characters survived: %q", text)
	}
	if !strings.HasPrefix(text, "第一行 第二行 ") || !strings.HasSuffix(text, "…") ||
		len([]rune(text)) != maxProviderErrorRunes+1 {
		t.Fatalf("text = %q (%d runes)", text, len([]rune(text)))
	}
	// 太短的密钥不做替换，免得把正常单词抹掉。
	if got := sanitizeProviderText("model abc is busy", []byte("abc")); got != "model abc is busy" {
		t.Fatalf("short key replaced: %q", got)
	}
}

// 「连不上」要分到管理员能动手的那一层。
func TestDetectorNamesTheNetworkLayerThatFailed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "dns", err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.kimi.example", IsNotFound: true}},
			want: "Provider 网络连接失败：域名解析失败，检查 Base URL 的主机名和服务器的 DNS",
		},
		{
			name: "refused", err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			want: "Provider 网络连接失败：对方拒绝连接，检查 Base URL 的地址和端口",
		},
		{
			name: "proxy", err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			want: "Provider 网络连接失败：连不上代理服务器，检查 HTTPS_PROXY 等代理设置",
		},
		{
			name: "dial timeout", err: &net.OpError{Op: "dial", Net: "tcp", Err: timeoutError{}},
			want: "Provider 网络连接失败：连接超时，检查服务器能否访问该地址",
		},
		{
			name: "other", err: errors.New("something odd"),
			want: "Provider 网络连接失败",
		},
	}
	for _, tc := range cases {
		detector := testDetector(t)
		detector.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, tc.err
		})}
		result := detector.DetectCapabilities(context.Background(), detectionCredentials(ports.ProviderTemperatureZero))
		if result.Passed || result.SafeMessage != tc.want {
			t.Errorf("%s: message = %q, want %q", tc.name, result.SafeMessage, tc.want)
		}
	}
}

// 证书这一类用真的 TLS 握手验：自签名证书的服务器，用不信任它的客户端去连。
func TestDetectorReportsUntrustedCertificate(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(passingProbe))
	}))
	defer server.Close()
	detector := testDetector(t)
	credentials := detectionCredentials(ports.ProviderTemperatureZero)
	credentials.BaseURL = server.URL + "/v1"
	result := detector.DetectCapabilities(context.Background(), credentials)
	if result.Passed || result.SafeMessage != "Provider 网络连接失败：TLS 证书校验失败，检查 Base URL 的主机名是否正确" {
		t.Fatalf("result = %#v", result)
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
