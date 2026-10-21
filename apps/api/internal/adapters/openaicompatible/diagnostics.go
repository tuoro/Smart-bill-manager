package openaicompatible

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// 能力检测是管理员排查连接问题的唯一入口。只说「拒绝了」「连接失败」的话，地址
// 写错、温度被拒、余额不足、DNS 解析不了在页面上一模一样，只能靠猜。所以检测失败
// 时带上 HTTP 状态码和供应商自己的报错原文，网络失败则区分到具体环节。
//
// 只对检测这样做：检测结果只给有配置权限的人看。供应商原文要先脱敏截断——
// 认证失败时不带原文，因为有的供应商会在报错里回显部分密钥。

const maxProviderErrorRunes = 200

func rejectionMessage(status int, body, apiKey []byte) string {
	summary := statusMessage(status) + fmt.Sprintf("（HTTP %d）", status)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return summary
	}
	if detail := providerErrorText(body, apiKey); detail != "" {
		return summary + "：" + detail
	}
	return summary
}

// providerErrorText 从 OpenAI 兼容的错误体里取出供应商的说明。认的形状有
// {"error":{"message":…}}、{"error":"…"} 和 {"message":"…"}；都不是就不展示，
// 不把任意响应体原样抛给页面。
func providerErrorText(body, apiKey []byte) string {
	var shaped struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(body, &shaped); err != nil {
		return ""
	}
	text := shaped.Message
	if len(shaped.Error) > 0 {
		var nested struct {
			Message string `json:"message"`
		}
		var plain string
		if json.Unmarshal(shaped.Error, &nested) == nil && nested.Message != "" {
			text = nested.Message
		} else if json.Unmarshal(shaped.Error, &plain) == nil && plain != "" {
			text = plain
		}
	}
	return sanitizeProviderText(text, apiKey)
}

func sanitizeProviderText(text string, apiKey []byte) string {
	if len(apiKey) >= 8 {
		text = string(bytes.ReplaceAll([]byte(text), apiKey, []byte("***")))
	}
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > maxProviderErrorRunes {
		runes := []rune(text)
		text = string(runes[:maxProviderErrorRunes]) + "…"
	}
	return text
}

// networkMessage 把连不上的原因分到管理员能动手的那一层：主机名、证书、代理、
// 端口还是超时。都对不上时只说网络连接失败，不展示底层错误原文。
func networkMessage(err error) string {
	var dnsError *net.DNSError
	var opError *net.OpError
	var certificateError *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	var invalidCertificate x509.CertificateInvalidError
	switch {
	case errors.As(err, &opError) && opError.Op == "proxyconnect":
		return "Provider 网络连接失败：连不上代理服务器，检查 HTTPS_PROXY 等代理设置"
	case errors.As(err, &dnsError):
		return "Provider 网络连接失败：域名解析失败，检查 Base URL 的主机名和服务器的 DNS"
	case errors.As(err, &certificateError), errors.As(err, &unknownAuthority),
		errors.As(err, &hostnameError), errors.As(err, &invalidCertificate):
		return "Provider 网络连接失败：TLS 证书校验失败，检查 Base URL 的主机名是否正确"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "Provider 网络连接失败：对方拒绝连接，检查 Base URL 的地址和端口"
	case errors.As(err, &opError) && opError.Timeout():
		return "Provider 网络连接失败：连接超时，检查服务器能否访问该地址"
	default:
		return "Provider 网络连接失败"
	}
}
