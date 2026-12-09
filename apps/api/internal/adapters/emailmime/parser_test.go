package emailmime

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

func TestParserExtractsOnlySafeHeadersAndAttachments(t *testing.T) {
	t.Parallel()
	png := []byte("synthetic-png-bytes")
	raw := strings.Join([]string{
		"From: Synthetic Sender <sender@example.invalid>",
		"To: archive@example.invalid",
		"Date: Sun, 31 Aug 2026 10:20:30 +0800",
		"Subject: =?UTF-8?B?5ZCI5oiQ6LSm5Y2V?=",
		"Content-Type: multipart/mixed; boundary=outer",
		"",
		"--outer",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<img src=https://remote.invalid/private><script>ignored()</script>",
		"--outer",
		"Content-Type: multipart/related; boundary=inner",
		"",
		"--inner",
		"Content-Type: image/png; name=invoice.png",
		"Content-Disposition: inline; filename=invoice.png",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(png),
		"--inner--",
		"--outer",
		"Content-Type: text/plain; name=notes.txt",
		"Content-Disposition: attachment; filename=notes.txt",
		"",
		"synthetic note",
		"--outer--",
		"",
	}, "\r\n")
	result := (Parser{}).Parse([]byte(raw))
	if result.BlockedCode != "" || result.Subject != "合成账单" || result.SenderAddress != "sender@example.invalid" {
		t.Fatalf("message = %#v", result)
	}
	if result.SentAt == nil || result.SentAt.Format("2006-01-02T15:04:05Z") != "2026-08-31T02:20:30Z" {
		t.Fatalf("sent_at = %v", result.SentAt)
	}
	if len(result.Attachments) != 2 || result.Attachments[0].Disposition != "inline" ||
		result.Attachments[0].Name != "invoice.png" || string(result.Attachments[0].Content) != string(png) ||
		result.Attachments[1].Name != "notes.txt" {
		t.Fatalf("attachments = %#v", result.Attachments)
	}
}

func TestParserBlocksInvalidAndBoundedMIMEWithoutPartialAttachments(t *testing.T) {
	t.Parallel()
	invalid := (Parser{}).Parse([]byte("not a mail header"))
	if invalid.BlockedCode != "email_mime_invalid" || len(invalid.Attachments) != 0 {
		t.Fatalf("invalid = %#v", invalid)
	}

	var parts strings.Builder
	parts.WriteString("From: sender@example.invalid\r\nSubject: 超限邮件\r\nDate: Sun, 31 Aug 2026 10:20:30 +0800\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n")
	for index := 0; index <= domain.MaxEmailAttachments; index++ {
		fmt.Fprintf(&parts, "--x\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=f-%03d.txt\r\n\r\nvalue\r\n", index)
	}
	parts.WriteString("--x--\r\n")
	limited := (Parser{}).Parse([]byte(parts.String()))
	if limited.BlockedCode != "email_attachment_limit_exceeded" || len(limited.Attachments) != 0 ||
		limited.Subject != "超限邮件" || limited.SenderAddress != "sender@example.invalid" || limited.SentAt == nil {
		t.Fatalf("limited = %#v", limited)
	}

	deep := "From: sender@example.invalid\r\nContent-Type: text/plain\r\n\r\nbody"
	for depth := 0; depth < domain.MaxEmailMIMEDepth; depth++ {
		boundary := fmt.Sprintf("b%d", depth)
		deep = fmt.Sprintf("From: sender@example.invalid\r\nContent-Type: multipart/mixed; boundary=%s\r\n\r\n--%s\r\n%s\r\n--%s--\r\n", boundary, boundary, deep, boundary)
	}
	deepResult := (Parser{}).Parse([]byte(deep))
	if deepResult.BlockedCode != "email_mime_depth_exceeded" || len(deepResult.Attachments) != 0 {
		t.Fatalf("deep = %#v", deepResult)
	}
}

func syntheticMultipartEmail(parts []string) string {
	lines := []string{
		"From: sender@example.invalid",
		"To: archive@example.invalid",
		"Subject: 附件隔离测试",
		"Date: Sun, 31 Aug 2026 10:20:30 +0800",
		"Content-Type: multipart/mixed; boundary=isolation",
		"",
	}
	for _, part := range parts {
		lines = append(lines, "--isolation", part)
	}
	lines = append(lines, "--isolation--", "")
	return strings.Join(lines, "\r\n")
}

func TestParserIsolatesAttachmentFailures(t *testing.T) {
	t.Parallel()
	goodPDF := []byte("%PDF-1.7\nsynthetic pdf\n")
	attachments := func(t *testing.T, parts ...string) []ports.ParsedEmailAttachment {
		t.Helper()
		result := (Parser{}).Parse([]byte(syntheticMultipartEmail(parts)))
		if result.BlockedCode != "" {
			t.Fatalf("message blocked: %s", result.BlockedCode)
		}
		if result.Subject != "附件隔离测试" || result.SenderAddress != "sender@example.invalid" || result.SentAt == nil {
			t.Fatalf("safe headers lost: %#v", result)
		}
		return result.Attachments
	}

	t.Run("corrupt base64 keeps sibling attachment", func(t *testing.T) {
		t.Parallel()
		parsed := attachments(t,
			"Content-Type: application/pdf; name=\"bad.pdf\"\r\nContent-Disposition: attachment; filename=\"bad.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n!!!not-base64!!!",
			"Content-Type: application/pdf; name=\"good.pdf\"\r\nContent-Disposition: attachment; filename=\"good.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(goodPDF),
		)
		if len(parsed) != 2 {
			t.Fatalf("attachments = %#v", parsed)
		}
		if parsed[0].SafeReasonCode != attachmentReasonDecodeFailed || len(parsed[0].Content) != 0 || parsed[0].Name != "bad.pdf" {
			t.Fatalf("bad attachment = %#v", parsed[0])
		}
		if parsed[1].SafeReasonCode != "" || !bytes.Equal(parsed[1].Content, goodPDF) || parsed[1].Name != "good.pdf" {
			t.Fatalf("good attachment = %#v", parsed[1])
		}
	})

	t.Run("unknown transfer encoding keeps sibling attachment", func(t *testing.T) {
		t.Parallel()
		parsed := attachments(t,
			"Content-Type: application/pdf; name=\"unknown.pdf\"\r\nContent-Disposition: attachment; filename=\"unknown.pdf\"\r\nContent-Transfer-Encoding: x-private\r\n\r\nbytes",
			"Content-Type: application/pdf; name=\"good.pdf\"\r\nContent-Disposition: attachment; filename=\"good.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(goodPDF),
		)
		if len(parsed) != 2 {
			t.Fatalf("attachments = %#v", parsed)
		}
		if parsed[0].SafeReasonCode != attachmentReasonDecodeFailed || len(parsed[0].Content) != 0 || parsed[0].Name != "unknown.pdf" {
			t.Fatalf("unknown encoding attachment = %#v", parsed[0])
		}
		if parsed[1].SafeReasonCode != "" || !bytes.Equal(parsed[1].Content, goodPDF) {
			t.Fatalf("good attachment = %#v", parsed[1])
		}
	})

	t.Run("invalid attachment header uses safe fallback name", func(t *testing.T) {
		t.Parallel()
		rawName := string(encodeHeaderText(t, simplifiedchinese.GBK, "发票.pdf"))
		parsed := attachments(t,
			"Content-Type: application/pdf\r\nContent-Disposition: attachment; filename="+rawName+"\r\n\r\nbytes",
			"Content-Type: application/pdf; name=\"good.pdf\"\r\nContent-Disposition: attachment; filename=\"good.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(goodPDF),
		)
		if len(parsed) != 2 {
			t.Fatalf("attachments = %#v", parsed)
		}
		if parsed[0].SafeReasonCode != attachmentReasonHeaderInvalid || parsed[0].Name != "附件-001" || parsed[0].Disposition != "attachment" || len(parsed[0].Content) != 0 {
			t.Fatalf("header-invalid attachment = %#v", parsed[0])
		}
		if parsed[1].SafeReasonCode != "" || parsed[1].Name != "good.pdf" {
			t.Fatalf("good attachment = %#v", parsed[1])
		}
	})

	t.Run("invalid content type name uses safe fallback name", func(t *testing.T) {
		t.Parallel()
		rawName := string(encodeHeaderText(t, simplifiedchinese.GBK, "发票.pdf"))
		parsed := attachments(t,
			"Content-Type: application/pdf; name="+rawName+"\r\nContent-Disposition: attachment\r\n\r\nbytes",
			"Content-Type: application/pdf; name=\"good.pdf\"\r\nContent-Disposition: attachment; filename=\"good.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(goodPDF),
		)
		if len(parsed) != 2 {
			t.Fatalf("attachments = %#v", parsed)
		}
		if parsed[0].SafeReasonCode != attachmentReasonHeaderInvalid || parsed[0].Name != "附件-001" {
			t.Fatalf("header-invalid attachment = %#v", parsed[0])
		}
		if parsed[1].SafeReasonCode != "" || parsed[1].Name != "good.pdf" {
			t.Fatalf("good attachment = %#v", parsed[1])
		}
	})

	t.Run("invalid body header is skipped", func(t *testing.T) {
		t.Parallel()
		parsed := attachments(t,
			"Content-Type: text/plain; charset\r\n\r\nbody text",
			"Content-Type: application/pdf; name=\"good.pdf\"\r\nContent-Disposition: attachment; filename=\"good.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(goodPDF),
		)
		if len(parsed) != 1 || parsed[0].Name != "good.pdf" || parsed[0].SafeReasonCode != "" {
			t.Fatalf("attachments = %#v", parsed)
		}
	})

	t.Run("root leaf attachment failure is isolated", func(t *testing.T) {
		t.Parallel()
		raw := "From: sender@example.invalid\r\nSubject: 根附件失败\r\nContent-Type: application/pdf; name=invoice.pdf\r\nContent-Disposition: attachment; filename=invoice.pdf\r\nContent-Transfer-Encoding: x-private\r\n\r\nbytes"
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != attachmentReasonDecodeFailed {
			t.Fatalf("root leaf result = %#v", result)
		}
	})

	t.Run("failed attachment still counts toward limit", func(t *testing.T) {
		t.Parallel()
		parts := make([]string, 0, domain.MaxEmailAttachments+1)
		for index := 0; index < domain.MaxEmailAttachments; index++ {
			name := fmt.Sprintf("f-%03d.txt", index)
			parts = append(parts, "Content-Type: text/plain; name=\""+name+"\"\r\nContent-Disposition: attachment; filename=\""+name+"\"\r\n\r\nvalue")
		}
		parts = append(parts, "Content-Type: text/plain; name=\"bad.txt\"\r\nContent-Disposition: attachment; filename=\"bad.txt\"\r\nContent-Transfer-Encoding: base64\r\n\r\n!!!bad!!!")
		result := (Parser{}).Parse([]byte(syntheticMultipartEmail(parts)))
		if result.BlockedCode != "email_attachment_limit_exceeded" || len(result.Attachments) != 0 {
			t.Fatalf("limit result = %#v", result)
		}
	})

	t.Run("nested multipart without boundary blocks whole message", func(t *testing.T) {
		t.Parallel()
		raw := "From: sender@example.invalid\r\nSubject: 嵌套无边界\r\nDate: Sun, 31 Aug 2026 10:20:30 +0800\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n--outer\r\nContent-Type: multipart/related\r\n\r\n--outer--\r\n"
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "email_mime_invalid" || len(result.Attachments) != 0 ||
			result.Subject != "嵌套无边界" || result.SenderAddress != "sender@example.invalid" || result.SentAt == nil {
			t.Fatalf("nested result = %#v", result)
		}
	})

	t.Run("multipart container without boundary blocks whole message", func(t *testing.T) {
		t.Parallel()
		for _, contentType := range []string{"multipart", "multipart / mixed", "multipart/mixed", "multipart/mixed; boundary"} {
			raw := "From: sender@example.invalid\r\nSubject: 无边界邮件\r\nDate: Sun, 31 Aug 2026 10:20:30 +0800\r\nContent-Type: " + contentType + "\r\n\r\nbody"
			result := (Parser{}).Parse([]byte(raw))
			if result.BlockedCode != "email_mime_invalid" || len(result.Attachments) != 0 ||
				result.Subject != "无边界邮件" || result.SenderAddress != "sender@example.invalid" || result.SentAt == nil {
				t.Fatalf("content type %q result = %#v", contentType, result)
			}
		}
	})
}

func TestParserAcceptsFiftyAttachmentsAndBlocksPartTwoHundredOne(t *testing.T) {
	t.Parallel()

	var attachments strings.Builder
	attachments.WriteString("From: sender@example.invalid\r\nContent-Type: multipart/mixed; boundary=a\r\n\r\n")
	for index := 0; index < domain.MaxEmailAttachments; index++ {
		fmt.Fprintf(&attachments, "--a\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=f-%03d.txt\r\n\r\nvalue\r\n", index)
	}
	attachments.WriteString("--a--\r\n")
	accepted := (Parser{}).Parse([]byte(attachments.String()))
	if accepted.BlockedCode != "" || len(accepted.Attachments) != domain.MaxEmailAttachments {
		t.Fatalf("fifty attachments = %#v", accepted)
	}

	var parts strings.Builder
	parts.WriteString("From: sender@example.invalid\r\nContent-Type: multipart/mixed; boundary=p\r\n\r\n")
	for index := 0; index < domain.MaxEmailMIMEParts; index++ {
		fmt.Fprintf(&parts, "--p\r\nContent-Type: text/plain\r\n\r\npart-%03d\r\n", index)
	}
	parts.WriteString("--p--\r\n")
	blocked := (Parser{}).Parse([]byte(parts.String()))
	if blocked.BlockedCode != "email_mime_part_limit_exceeded" || len(blocked.Attachments) != 0 {
		t.Fatalf("part 201 = %#v", blocked)
	}
}

func encodeHeaderText(t *testing.T, characterEncoding encoding.Encoding, value string) []byte {
	t.Helper()
	encoded, err := characterEncoding.NewEncoder().Bytes([]byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func headerWord(label string, data []byte, quotedPrintable bool) string {
	if quotedPrintable {
		return mime.QEncoding.Encode(label, string(data))
	}
	return mime.BEncoding.Encode(label, string(data))
}

func percentEncodeHeaderBytes(data []byte) string {
	var builder strings.Builder
	for _, character := range data {
		fmt.Fprintf(&builder, "%%%02X", character)
	}
	return builder.String()
}

func parseSyntheticSubject(t *testing.T, subject string) string {
	t.Helper()
	result := (Parser{}).Parse([]byte(strings.Join([]string{
		"From: sender@example.invalid",
		"To: archive@example.invalid",
		"Subject: " + subject,
		"Content-Type: text/plain; charset=utf-8",
		"",
		"synthetic body",
	}, "\r\n")))
	if result.BlockedCode != "" {
		t.Fatalf("subject %q blocked: %s", subject, result.BlockedCode)
	}
	return result.Subject
}

func parseSyntheticAttachmentName(t *testing.T, contentType, disposition string) string {
	t.Helper()
	lines := []string{
		"From: sender@example.invalid",
		"Content-Type: " + contentType,
	}
	if disposition != "" {
		lines = append(lines, "Content-Disposition: "+disposition)
	}
	lines = append(lines, "", "synthetic body")
	result := (Parser{}).Parse([]byte(strings.Join(lines, "\r\n")))
	if result.BlockedCode != "" {
		t.Fatalf("attachment blocked: %s", result.BlockedCode)
	}
	if len(result.Attachments) != 1 {
		t.Fatalf("attachments = %d, want 1", len(result.Attachments))
	}
	return result.Attachments[0].Name
}

func TestParserDecodesNonUTF8Headers(t *testing.T) {
	t.Parallel()
	t.Run("encoded words", func(t *testing.T) {
		cases := []struct {
			name              string
			label             string
			text              string
			characterEncoding encoding.Encoding
			quotedPrintable   bool
		}{
			{name: "gbk-b", label: "GBK", text: "电子发票", characterEncoding: simplifiedchinese.GBK},
			{name: "gbk-q", label: "GBK", text: "电子发票", characterEncoding: simplifiedchinese.GBK, quotedPrintable: true},
			{name: "gb2312", label: "gb2312", text: "电子发票", characterEncoding: simplifiedchinese.GBK},
			{name: "gb18030", label: "gb18030", text: "电子发票", characterEncoding: simplifiedchinese.GB18030},
			{name: "big5", label: "big5", text: "發票", characterEncoding: traditionalchinese.Big5},
			{name: "shift-jis", label: "shift_jis", text: "請求書", characterEncoding: japanese.ShiftJIS},
			{name: "euc-kr", label: "euc-kr", text: "영수증", characterEncoding: korean.EUCKR},
			{name: "iso-2022-jp", label: "iso-2022-jp", text: "請求書", characterEncoding: japanese.ISO2022JP},
			{name: "windows-1252", label: "windows-1252", text: "Café €", characterEncoding: charmap.Windows1252},
			{name: "iso-8859-1", label: "ISO-8859-1", text: "Café", characterEncoding: charmap.ISO8859_1},
			{name: "utf-8", label: "UTF-8", text: "电子发票", characterEncoding: encoding.Nop},
		}
		for _, test := range cases {
			t.Run(test.name, func(t *testing.T) {
				data := encodeHeaderText(t, test.characterEncoding, test.text)
				got := parseSyntheticSubject(t, headerWord(test.label, data, test.quotedPrintable))
				if got != test.text {
					t.Fatalf("decoded subject = %q, want %q", got, test.text)
				}
			})
		}
	})

	t.Run("adjacent words with different charsets", func(t *testing.T) {
		first := headerWord("GBK", encodeHeaderText(t, simplifiedchinese.GBK, "电子"), false)
		second := headerWord("big5", encodeHeaderText(t, traditionalchinese.Big5, "發票"), false)
		if got := parseSyntheticSubject(t, first+" "+second); got != "电子發票" {
			t.Fatalf("adjacent decoded subject = %q", got)
		}
	})

	t.Run("rfc2231 parameters", func(t *testing.T) {
		gbkName := encodeHeaderText(t, simplifiedchinese.GBK, "电子发票.pdf")
		encodedName := percentEncodeHeaderBytes(gbkName)
		cases := []struct {
			name        string
			contentType string
			disposition string
			want        string
		}{
			{
				name:        "single filename extended",
				contentType: "application/pdf",
				disposition: "attachment; filename*=GBK''" + encodedName,
				want:        "电子发票.pdf",
			},
			{
				name:        "extended continuation",
				contentType: "application/pdf",
				disposition: "attachment; filename*0*=GBK''" + percentEncodeHeaderBytes(gbkName[:3]) + "; filename*1*=" + percentEncodeHeaderBytes(gbkName[3:]),
				want:        "电子发票.pdf",
			},
			{
				name:        "plain continuation",
				contentType: "application/pdf",
				disposition: `attachment; filename*0="电子"; filename*1="发票.pdf"`,
				want:        "电子发票.pdf",
			},
			{
				name:        "content type name extended",
				contentType: "application/pdf; name*=GBK''" + encodedName,
				disposition: "attachment",
				want:        "电子发票.pdf",
			},
			{
				name:        "content type name continuation",
				contentType: "application/pdf; name*0*=GBK''" + percentEncodeHeaderBytes(gbkName[:3]) + "; name*1*=" + percentEncodeHeaderBytes(gbkName[3:]),
				disposition: "attachment",
				want:        "电子发票.pdf",
			},
			{
				name:        "uppercase filename extended",
				contentType: "application/pdf",
				disposition: "attachment; FILENAME*=GBK''" + encodedName,
				want:        "电子发票.pdf",
			},
			{
				name:        "utf8 extended stays standard-library",
				contentType: "application/pdf",
				disposition: "attachment; filename*=UTF-8''" + percentEncodeHeaderBytes([]byte("电子发票.pdf")),
				want:        "电子发票.pdf",
			},
			{
				name:        "latin1 extended",
				contentType: "application/pdf",
				disposition: "attachment; filename*=ISO-8859-1''caf%E9.pdf",
				want:        "café.pdf",
			},
			{
				// 0x80 在 Latin-1 中是 C1 控制符（随后被 safeHeader 剔除），在
				// windows-1252 中却是欧元符号；用它可以区分两条映射。
				name:        "latin1 differs from windows-1252",
				contentType: "application/pdf",
				disposition: "attachment; filename*=ISO-8859-1''caf%80.pdf",
				want:        "caf.pdf",
			},
		}
		for _, test := range cases {
			t.Run(test.name, func(t *testing.T) {
				if got := parseSyntheticAttachmentName(t, test.contentType, test.disposition); got != test.want {
					t.Fatalf("decoded attachment name = %q, want %q", got, test.want)
				}
			})
		}
	})

	t.Run("raw eight-bit fallback", func(t *testing.T) {
		rawSubject := string(encodeHeaderText(t, simplifiedchinese.GBK, "电子发票"))
		if utf8.ValidString(rawSubject) {
			t.Fatal("synthetic raw subject unexpectedly valid UTF-8")
		}
		if got := parseSyntheticSubject(t, rawSubject); got != "电子发票" {
			t.Fatalf("raw GBK subject = %q", got)
		}
		rawName := string(encodeHeaderText(t, simplifiedchinese.GBK, "电子发票.pdf"))
		if utf8.ValidString(rawName) {
			t.Fatal("synthetic raw filename unexpectedly valid UTF-8")
		}
		if got := parseSyntheticAttachmentName(t, "application/pdf", `attachment; filename="`+rawName+`"`); got != "电子发票.pdf" {
			t.Fatalf("raw GBK filename = %q", got)
		}
		if got := parseSyntheticSubject(t, "电子发票"); got != "电子发票" {
			t.Fatalf("valid UTF-8 subject changed: %q", got)
		}
	})

	t.Run("unknown charset stays literal and does not block", func(t *testing.T) {
		word := "=?X-UNKNOWN?B?" + base64.StdEncoding.EncodeToString([]byte("abc")) + "?="
		if got := parseSyntheticSubject(t, word); got != word {
			t.Fatalf("unknown charset subject = %q, want literal %q", got, word)
		}
		if got := parseSyntheticAttachmentName(t, `text/plain; name="`+word+`"`, "inline"); got != word {
			t.Fatalf("unknown charset filename = %q, want literal %q", got, word)
		}
	})

	t.Run("decoded control characters are stripped", func(t *testing.T) {
		data := append(encodeHeaderText(t, simplifiedchinese.GBK, "发票"), '\n', 0x00)
		data = append(data, encodeHeaderText(t, simplifiedchinese.GBK, "伪造")...)
		if got := parseSyntheticSubject(t, headerWord("GBK", data, false)); got != "发票伪造" {
			t.Fatalf("subject with decoded control characters = %q", got)
		}
		if got := parseSyntheticAttachmentName(t, "application/pdf", "attachment; filename*=GBK''"+percentEncodeHeaderBytes(data)+".pdf"); got != "发票伪造.pdf" {
			t.Fatalf("filename with decoded control characters = %q", got)
		}
	})

	t.Run("decoding failure stays literal and does not block", func(t *testing.T) {
		word := "=?GBK?B?" + base64.StdEncoding.EncodeToString([]byte{0xff, 0xff}) + "?="
		if got := parseSyntheticSubject(t, word); got != word {
			t.Fatalf("failed decode subject = %q, want literal %q", got, word)
		}
	})

	t.Run("length limit applies after decoding", func(t *testing.T) {
		// 解码后 300 个字符未超上限，但原始 B 编码词本身远超 500 字符；若长度
		// 在解码前测量，这个用例会被误判为空主题。
		text := strings.Repeat("发", 300)
		data := encodeHeaderText(t, simplifiedchinese.GBK, text)
		if got := parseSyntheticSubject(t, headerWord("GBK", data, false)); got != text {
			t.Fatalf("decoded length limit subject = %q", got)
		}
	})

	t.Run("nfkc applies after decoding", func(t *testing.T) {
		data := encodeHeaderText(t, simplifiedchinese.GBK, "ＡＢＣ")
		if got := parseSyntheticSubject(t, headerWord("GBK", data, false)); got != "ABC" {
			t.Fatalf("nfkc subject = %q", got)
		}
	})
}

func syntheticMultipartDocument(parts ...string) string {
	lines := []string{
		"From: sender@example.invalid",
		"To: archive@example.invalid",
		"Subject: inline related",
		"Date: Sun, 31 Aug 2026 10:20:30 +0800",
		"Content-Type: multipart/mixed; boundary=outer",
		"",
	}
	for _, part := range parts {
		lines = append(lines, "--outer", part)
	}
	lines = append(lines, "--outer--", "")
	return strings.Join(lines, "\r\n")
}

func syntheticRelatedContainer(parts ...string) string {
	lines := []string{"Content-Type: multipart/related; boundary=related", ""}
	for _, part := range parts {
		lines = append(lines, "--related", part)
	}
	lines = append(lines, "--related--")
	return strings.Join(lines, "\r\n")
}

func syntheticImagePart(name, disposition, contentID string, content []byte) string {
	headers := []string{`Content-Type: image/png; name="` + name + `"`}
	if disposition != "" {
		headers = append(headers, "Content-Disposition: "+disposition)
	}
	if contentID != "" {
		headers = append(headers, "Content-ID: "+contentID)
	}
	headers = append(headers, "Content-Transfer-Encoding: base64", "", base64.StdEncoding.EncodeToString(content))
	return strings.Join(headers, "\r\n")
}

func TestParserMarksInlineRelatedResources(t *testing.T) {
	t.Parallel()
	png := []byte("synthetic-png")
	pdf := []byte("%PDF-1.7\nsynthetic pdf\n")
	pdfPart := strings.Join([]string{
		`Content-Type: application/pdf; name="invoice.pdf"`,
		`Content-Disposition: attachment; filename="invoice.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pdf),
	}, "\r\n")

	t.Run("related cid inline image keeps content and does not change sibling pdf", func(t *testing.T) {
		t.Parallel()
		raw := syntheticMultipartDocument(
			syntheticRelatedContainer(syntheticImagePart("logo.png", `inline; filename="logo.png"`, "<logo>", png)),
			pdfPart,
		)
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 2 {
			t.Fatalf("result = %#v", result)
		}
		logo := result.Attachments[0]
		if logo.SafeReasonCode != attachmentReasonInlineImage || !bytes.Equal(logo.Content, png) ||
			logo.Name != "logo.png" || logo.Disposition != "inline" {
			t.Fatalf("inline image = %#v", logo)
		}
		if result.Attachments[1].SafeReasonCode != "" || !bytes.Equal(result.Attachments[1].Content, pdf) {
			t.Fatalf("pdf = %#v", result.Attachments[1])
		}
	})

	t.Run("related cid without disposition is inline", func(t *testing.T) {
		t.Parallel()
		raw := syntheticMultipartDocument(syntheticRelatedContainer(syntheticImagePart("no-disposition.png", "", "<no-disposition>", png)))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != attachmentReasonInlineImage {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("top level related cid resource is inline", func(t *testing.T) {
		t.Parallel()
		raw := strings.Join([]string{
			"From: sender@example.invalid",
			"To: archive@example.invalid",
			"Subject: top level related",
			"Content-Type: multipart/related; boundary=toprelated",
			"",
			"--toprelated",
			syntheticImagePart("logo.png", `inline; filename="logo.png"`, "<logo>", png),
			"--toprelated--",
			"",
		}, "\r\n")
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != attachmentReasonInlineImage {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("non-image related cid resource is inline", func(t *testing.T) {
		t.Parallel()
		css := []byte("body { color: red }")
		cssPart := strings.Join([]string{
			`Content-Type: text/css; name="style.css"`,
			`Content-Disposition: inline; filename="style.css"`,
			"Content-ID: <style>",
			"Content-Transfer-Encoding: base64",
			"",
			base64.StdEncoding.EncodeToString(css),
		}, "\r\n")
		raw := syntheticMultipartDocument(syntheticRelatedContainer(cssPart))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 ||
			result.Attachments[0].SafeReasonCode != attachmentReasonInlineImage || !bytes.Equal(result.Attachments[0].Content, css) {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("decode failure wins over inline classification", func(t *testing.T) {
		t.Parallel()
		badPart := strings.Join([]string{
			`Content-Type: image/png; name="bad.png"`,
			`Content-Disposition: inline; filename="bad.png"`,
			"Content-ID: <bad>",
			"Content-Transfer-Encoding: base64",
			"",
			"!!!not-base64!!!",
		}, "\r\n")
		raw := syntheticMultipartDocument(syntheticRelatedContainer(badPart))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 ||
			result.Attachments[0].SafeReasonCode != attachmentReasonDecodeFailed || len(result.Attachments[0].Content) != 0 {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("related image without cid stays a normal attachment", func(t *testing.T) {
		t.Parallel()
		raw := syntheticMultipartDocument(syntheticRelatedContainer(syntheticImagePart("ticket.png", `inline; filename="ticket.png"`, "", png)))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != "" {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("related cid explicit attachment stays a normal attachment", func(t *testing.T) {
		t.Parallel()
		raw := syntheticMultipartDocument(syntheticRelatedContainer(syntheticImagePart("invoice.png", `attachment; filename="invoice.png"`, "<invoice>", png)))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != "" {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("mixed inline image stays a normal attachment", func(t *testing.T) {
		t.Parallel()
		raw := syntheticMultipartDocument(syntheticImagePart("ticket.png", `inline; filename="ticket.png"`, "", png))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != "" {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("mixed inline image with cid stays a normal attachment", func(t *testing.T) {
		t.Parallel()
		raw := syntheticMultipartDocument(syntheticImagePart("ticket.png", `inline; filename="ticket.png"`, "<orphan>", png))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != "" {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("direct parent related is inline under multipart alternative", func(t *testing.T) {
		t.Parallel()
		image := syntheticImagePart("nested.png", `inline; filename="nested.png"`, "<nested>", png)
		alternative := strings.Join([]string{
			"Content-Type: multipart/alternative; boundary=alternative",
			"",
			"--alternative",
			syntheticRelatedContainer(image),
			"--alternative--",
		}, "\r\n")
		raw := syntheticMultipartDocument(alternative)
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != attachmentReasonInlineImage {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("related wrapper does not make alternative leaf inline", func(t *testing.T) {
		t.Parallel()
		image := syntheticImagePart("nested.png", `inline; filename="nested.png"`, "<nested>", png)
		alternative := strings.Join([]string{
			"Content-Type: multipart/alternative; boundary=altinner",
			"",
			"--altinner",
			image,
			"--altinner--",
		}, "\r\n")
		related := strings.Join([]string{
			"Content-Type: multipart/related; boundary=relouter",
			"",
			"--relouter",
			alternative,
			"--relouter--",
		}, "\r\n")
		raw := syntheticMultipartDocument(related)
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "" || len(result.Attachments) != 1 || result.Attachments[0].SafeReasonCode != "" {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("inline resources count toward attachment limit", func(t *testing.T) {
		t.Parallel()
		parts := make([]string, 0, domain.MaxEmailAttachments+1)
		for index := 0; index <= domain.MaxEmailAttachments; index++ {
			name := fmt.Sprintf("logo-%03d.png", index)
			parts = append(parts, syntheticImagePart(name, `inline; filename="`+name+`"`, fmt.Sprintf("<logo-%03d>", index), png))
		}
		raw := syntheticMultipartDocument(syntheticRelatedContainer(parts...))
		result := (Parser{}).Parse([]byte(raw))
		if result.BlockedCode != "email_attachment_limit_exceeded" || len(result.Attachments) != 0 || result.Subject != "inline related" {
			t.Fatalf("quota result = %#v", result)
		}
	})
}
