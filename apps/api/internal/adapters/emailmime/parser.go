package emailmime

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/unicode/norm"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

type Parser struct{}

const (
	attachmentReasonDecodeFailed  = "attachment_decode_failed"
	attachmentReasonHeaderInvalid = "attachment_header_invalid"
	attachmentReasonInlineImage   = "inline_image"

	maxEncodedWordBytes = 1 << 20
	maxRFC2231Segments  = 100
	maxRFC2231Bytes     = 64 << 10
)

var headerWordDecoder = &mime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		data, err := io.ReadAll(io.LimitReader(input, maxEncodedWordBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxEncodedWordBytes {
			return nil, fmt.Errorf("header encoded word exceeds %d bytes", maxEncodedWordBytes)
		}
		decoded, err := decodeCharset(charset, data)
		if err != nil {
			return nil, err
		}
		return strings.NewReader(decoded), nil
	},
}

func (Parser) Parse(raw []byte) ports.ParsedEmail {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return blocked("email_mime_invalid", "邮件格式无法解析")
	}
	result := ports.ParsedEmail{
		Subject:       safeHeader(message.Header.Get("Subject"), 500),
		SenderAddress: senderAddress(message.Header.Get("From")),
		SentAt:        sentTime(message.Header.Get("Date")),
		Attachments:   []ports.ParsedEmailAttachment{},
	}
	state := parseState{result: &result}
	if err := state.walk(textproto.MIMEHeader(message.Header), message.Body, 1, ""); err != nil {
		// 结构性错误无法继续解析，整封仍 blocked；但已经安全解析出来的头要保留，
		// 方便用户在列表里认出是哪封邮件。附件不保留，避免半封邮件被当成完整归档。
		result.BlockedCode = parseErrorCode(err)
		result.SafeErrorText = parseErrorText(err)
		result.Attachments = []ports.ParsedEmailAttachment{}
		return result
	}
	return result
}

type parseState struct {
	parts       int
	attachments int
	result      *ports.ParsedEmail
}

func (s *parseState) walk(header textproto.MIMEHeader, body io.Reader, depth int, parentMediaType string) error {
	if depth > domain.MaxEmailMIMEDepth {
		return errMIMEDepth
	}
	s.parts++
	if s.parts > domain.MaxEmailMIMEParts {
		return errMIMEParts
	}
	rawContentType := header.Get("Content-Type")
	mediaType, parameters, err := parseContentType(rawContentType)
	if err != nil {
		// multipart 容器的类型都解析不出来就无法继续展开，只能拦下整封；
		// 叶子 part 的头错误按“是否像附件”隔离。
		if looksLikeMultipart(rawContentType) {
			return errMIMEInvalid
		}
		return s.archiveLeafHeaderFailure(header, "")
	}
	if mediaType == "multipart" || mediaType == "multipart/" {
		// 缺 subtype 的容器声明无法展开，按结构性错误阻断。
		return errMIMEInvalid
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := parameters["boundary"]
		if boundary == "" {
			return errMIMEInvalid
		}
		reader := multipart.NewReader(body, boundary)
		for {
			part, partErr := reader.NextPart()
			if errors.Is(partErr, io.EOF) {
				return nil
			}
			if partErr != nil {
				return errMIMEInvalid
			}
			walkErr := s.walk(part.Header, part, depth+1, mediaType)
			_ = part.Close()
			if walkErr != nil {
				return walkErr
			}
		}
	}
	// 正文内嵌资源只看直接父容器：multipart/mixed 里 inline 的票据截图仍要
	// 正常识别；只有 multipart/related 下带非空 Content-ID、且没有显式写成
	// attachment 的叶子 part 才是 HTML 正文引用的资源。
	inlineResource := parentMediaType == "multipart/related" &&
		contentIDPresent(header.Get("Content-ID")) &&
		!explicitAttachmentDisposition(header.Get("Content-Disposition"))
	name, disposition, attachment, err := attachmentIdentity(header, parameters)
	if err != nil {
		return s.archiveLeafHeaderFailure(header, mediaType)
	}
	if !attachment {
		return nil
	}
	if err := s.reserveAttachment(); err != nil {
		return err
	}
	decoded, err := transferDecodedReader(header.Get("Content-Transfer-Encoding"), body)
	if err != nil {
		s.appendAttachment(name, mediaType, disposition, attachmentReasonDecodeFailed, nil)
		return nil
	}
	content, err := io.ReadAll(io.LimitReader(decoded, domain.MaxEmailMessageBytes+1))
	if err != nil || int64(len(content)) > domain.MaxEmailMessageBytes {
		s.appendAttachment(name, mediaType, disposition, attachmentReasonDecodeFailed, nil)
		return nil
	}
	reason := ""
	if inlineResource {
		reason = attachmentReasonInlineImage
	}
	s.appendAttachment(name, mediaType, disposition, reason, content)
	return nil
}

func contentIDPresent(value string) bool {
	return strings.Trim(strings.TrimSpace(value), "<>") != ""
}

func explicitAttachmentDisposition(value string) bool {
	first, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(value)), ";")
	return strings.TrimSpace(first) == "attachment"
}

func (s *parseState) reserveAttachment() error {
	s.attachments++
	if s.attachments > domain.MaxEmailAttachments {
		return errAttachmentLimit
	}
	return nil
}

func (s *parseState) appendAttachment(name, mediaType, disposition, reason string, content []byte) {
	s.result.Attachments = append(s.result.Attachments, ports.ParsedEmailAttachment{
		PartIndex:      s.attachments,
		Name:           safeHeader(name, 1000),
		MIME:           mediaType,
		Disposition:    disposition,
		Content:        content,
		SafeReasonCode: reason,
	})
}

func (s *parseState) archiveLeafHeaderFailure(header textproto.MIMEHeader, mediaType string) error {
	if !headerLooksLikeAttachment(header) {
		return nil
	}
	if err := s.reserveAttachment(); err != nil {
		return err
	}
	// 头部坏了就不能再相信其中的名字；用既有安全替代名，并明确标记只归档。
	s.appendAttachment(fmt.Sprintf("附件-%03d", s.attachments), mediaType, "attachment", attachmentReasonHeaderInvalid, nil)
	return nil
}

func looksLikeMultipart(value string) bool {
	// 容忍缺 subtype 的 "multipart" 与 "multipart / mixed" 这类空格写法：它们虽然
	// 解析失败，但意图明确是容器，继续当叶子跳过会隐藏整封邮件的结构失败。
	first, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(value)), ";")
	first = strings.ReplaceAll(strings.ReplaceAll(first, " ", ""), "\t", "")
	return first == "multipart" || strings.HasPrefix(first, "multipart/")
}

// headerLooksLikeAttachment 在头部解析失败时做保守判定：Content-Disposition 的
// 类型是 attachment，或原始头里出现了 filename/name 参数。宁可把一个可疑 part
// 当作附件归档，也不要让整封邮件因为一个坏 part 被拦下。
func headerLooksLikeAttachment(header textproto.MIMEHeader) bool {
	disposition := strings.TrimSpace(header.Get("Content-Disposition"))
	if explicitAttachmentDisposition(disposition) {
		return true
	}
	for _, value := range []string{disposition, header.Get("Content-Type")} {
		for name := range scanMediaParameters(value) {
			if name == "filename" || strings.HasPrefix(name, "filename*") ||
				name == "name" || strings.HasPrefix(name, "name*") {
				return true
			}
		}
		lowered := strings.ToLower(value)
		if strings.Contains(lowered, "filename") || strings.Contains(lowered, "name=") || strings.Contains(lowered, "name*=") {
			return true
		}
	}
	return false
}

func parseContentType(value string) (string, map[string]string, error) {
	if strings.TrimSpace(value) == "" {
		return "text/plain", map[string]string{}, nil
	}
	mediaType, parameters, err := mime.ParseMediaType(value)
	if err != nil {
		return "", nil, err
	}
	return strings.ToLower(mediaType), withRecoveredRFC2231Parameter(value, "name", parameters), nil
}

func attachmentIdentity(
	header textproto.MIMEHeader,
	contentTypeParameters map[string]string,
) (string, string, bool, error) {
	disposition := ""
	parameters := map[string]string{}
	if raw := strings.TrimSpace(header.Get("Content-Disposition")); raw != "" {
		parsed, parsedParameters, err := mime.ParseMediaType(raw)
		if err != nil {
			return "", "", false, err
		}
		disposition = strings.ToLower(parsed)
		parameters = withRecoveredRFC2231Parameter(raw, "filename", parsedParameters)
	}
	name := parameters["filename"]
	if name == "" {
		name = contentTypeParameters["name"]
	}
	name = decodeHeaderValue(name)
	attachment := disposition == "attachment" || name != ""
	if !attachment {
		return "", "", false, nil
	}
	if disposition != "inline" {
		disposition = "attachment"
	}
	return name, disposition, true, nil
}

func transferDecodedReader(encoding string, source io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "7bit", "8bit", "binary":
		return source, nil
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, source), nil
	case "quoted-printable":
		return quotedprintable.NewReader(source), nil
	default:
		return nil, errAttachmentDecode
	}
}

func safeHeader(value string, maximum int) string {
	value = decodeHeaderValue(value)
	value = strings.TrimSpace(norm.NFKC.String(value))
	if len([]rune(value)) > maximum {
		return ""
	}
	return strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return -1
		}
		return character
	}, value)
}

// decodeHeaderValue 解码 RFC 2047 编码词。老客户端还可能把 GBK/GB18030 原始字节
// 直接写进未编码头；只有整段不是合法 UTF-8 时才按 GB18030 解读，失败则保留原值。
// 这是面向中文用户的启发式，不会重新解读合法 UTF-8。
func decodeHeaderValue(value string) string {
	if !utf8.ValidString(value) {
		if decoded, err := decodeCharset("gb18030", []byte(value)); err == nil {
			value = decoded
		}
	}
	if decoded, err := headerWordDecoder.DecodeHeader(value); err == nil {
		return decoded
	}
	return value
}

// decodeCharset 把指定字符集的字节转换成 UTF-8。未知字符集、非法字节以及解码器
// 用 U+FFFD 兜底的输入都返回错误；调用方据此保留原始值。
func decodeCharset(label string, data []byte) (string, error) {
	label = strings.ToLower(strings.TrimSpace(label))
	switch label {
	case "utf-8":
		if !utf8.Valid(data) {
			return "", fmt.Errorf("invalid UTF-8 for charset %q", label)
		}
		return string(data), nil
	case "us-ascii":
		for _, character := range data {
			if character >= 0x80 {
				return "", fmt.Errorf("non-ASCII byte for charset %q", label)
			}
		}
		return string(data), nil
	case "iso-8859-1":
		// htmlindex 把 iso-8859-1 映射到 windows-1252；邮件头按 Latin-1 解读才与
		// 标准库 WordDecoder 的既有行为一致。
		runes := make([]rune, len(data))
		for index, character := range data {
			runes[index] = rune(character)
		}
		return string(runes), nil
	}
	characterEncoding, err := htmlindex.Get(label)
	if err != nil {
		return "", err
	}
	decoded, err := characterEncoding.NewDecoder().Bytes(data)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(decoded) || bytes.ContainsRune(decoded, utf8.RuneError) {
		return "", fmt.Errorf("invalid %q header bytes", label)
	}
	return string(decoded), nil
}

type rfc2231Piece struct {
	encoded bool
	value   string
}

// withRecoveredRFC2231Parameter 用原始头补回标准库丢弃的 filename*/name*。
// Go 的 mime.ParseMediaType 只解码 utf-8/us-ascii：其他字符集的单段扩展参数会被
// 整段丢弃，续行则只留下后续段，因此这里直接解原始参数并覆盖。
func withRecoveredRFC2231Parameter(rawHeader, base string, parameters map[string]string) map[string]string {
	decoded, ok := recoverRFC2231Parameter(rawHeader, base)
	if !ok {
		return parameters
	}
	if parameters == nil {
		parameters = map[string]string{}
	}
	parameters[base] = decoded
	return parameters
}

func recoverRFC2231Parameter(rawHeader, base string) (string, bool) {
	parameters := scanMediaParameters(rawHeader)
	if value, ok := parameters[base+"*"]; ok {
		charset, encoded, ok := splitRFC2231Value(value)
		if !ok || stdlibRFC2231Charset(charset) {
			return "", false
		}
		data, ok := percentDecode(encoded)
		if !ok {
			return "", false
		}
		decoded, err := decodeCharset(charset, data)
		if err != nil {
			return "", false
		}
		return decoded, true
	}
	pieces := make(map[int]rfc2231Piece)
	for key, value := range parameters {
		if !strings.HasPrefix(key, base+"*") {
			continue
		}
		suffix := key[len(base)+1:]
		encoded := strings.HasSuffix(suffix, "*")
		if encoded {
			suffix = strings.TrimSuffix(suffix, "*")
		}
		index, ok := decimalIndex(suffix)
		if !ok || index >= maxRFC2231Segments {
			continue
		}
		if _, exists := pieces[index]; exists {
			return "", false
		}
		pieces[index] = rfc2231Piece{encoded: encoded, value: value}
	}
	first, ok := pieces[0]
	if !ok || !first.encoded {
		return "", false
	}
	charset, encodedFirst, ok := splitRFC2231Value(first.value)
	if !ok || stdlibRFC2231Charset(charset) {
		return "", false
	}
	data := make([]byte, 0, len(encodedFirst))
	for index := 0; index < len(pieces); index++ {
		piece, ok := pieces[index]
		if !ok {
			return "", false
		}
		var segment []byte
		switch {
		case index == 0:
			segment, ok = percentDecode(encodedFirst)
		case piece.encoded:
			segment, ok = percentDecode(piece.value)
		default:
			segment = []byte(piece.value)
			ok = true
		}
		if !ok {
			return "", false
		}
		data = append(data, segment...)
		if len(data) > maxRFC2231Bytes {
			return "", false
		}
	}
	decoded, err := decodeCharset(charset, data)
	if err != nil {
		return "", false
	}
	return decoded, true
}

func splitRFC2231Value(value string) (string, string, bool) {
	charset, rest, ok := strings.Cut(value, "'")
	if !ok {
		return "", "", false
	}
	_, encoded, ok := strings.Cut(rest, "'")
	if !ok {
		return "", "", false
	}
	charset = strings.ToLower(strings.TrimSpace(charset))
	if charset == "" {
		return "", "", false
	}
	return charset, encoded, true
}

// stdlibRFC2231Charset 对应 Go 1.26 mime.ParseMediaType 已能解码的扩展参数字符集。
func stdlibRFC2231Charset(charset string) bool {
	switch charset {
	case "utf-8", "us-ascii":
		return true
	default:
		return false
	}
}

func decimalIndex(value string) (int, bool) {
	if value == "" || len(value) > 3 {
		return 0, false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, false
		}
	}
	index, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	return index, true
}

func percentDecode(value string) ([]byte, bool) {
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return nil, false
	}
	return []byte(decoded), true
}

// scanMediaParameters 只用于从原始头捡回 RFC 2231 扩展参数。它也会在标准库解析
// 失败时被调用（例如判定畸形头是否像附件），因此必须容忍畸形输入；遇到无法理解
// 的部分就停止，不改变既有解析结果。
func scanMediaParameters(rawHeader string) map[string]string {
	parameters := make(map[string]string)
	index := strings.IndexByte(rawHeader, ';')
	if index < 0 {
		return parameters
	}
	index++
	for index < len(rawHeader) {
		for index < len(rawHeader) && (rawHeader[index] == ' ' || rawHeader[index] == '\t') {
			index++
		}
		if index >= len(rawHeader) {
			break
		}
		nameStart := index
		for index < len(rawHeader) && rawHeader[index] != '=' && rawHeader[index] != ';' {
			index++
		}
		name := strings.ToLower(strings.TrimSpace(rawHeader[nameStart:index]))
		if index >= len(rawHeader) {
			break
		}
		if rawHeader[index] == ';' {
			index++
			continue
		}
		index++
		for index < len(rawHeader) && (rawHeader[index] == ' ' || rawHeader[index] == '\t') {
			index++
		}
		value := ""
		if index < len(rawHeader) && rawHeader[index] == '"' {
			index++
			var builder strings.Builder
			terminated := false
			for index < len(rawHeader) {
				character := rawHeader[index]
				if character == '\\' {
					if index+1 < len(rawHeader) {
						builder.WriteByte(rawHeader[index+1])
						index += 2
					} else {
						index++
					}
					continue
				}
				if character == '"' {
					index++
					terminated = true
					break
				}
				builder.WriteByte(character)
				index++
			}
			if !terminated {
				return parameters
			}
			value = builder.String()
		} else {
			valueStart := index
			for index < len(rawHeader) && rawHeader[index] != ';' {
				index++
			}
			value = strings.TrimRight(rawHeader[valueStart:index], " \t")
		}
		if name != "" {
			parameters[name] = value
		}
		if index < len(rawHeader) && rawHeader[index] == ';' {
			index++
		}
	}
	return parameters
}

func senderAddress(value string) string {
	parsed, err := mail.ParseAddress(value)
	if err != nil || len(parsed.Address) > 254 {
		return ""
	}
	return strings.ToLower(parsed.Address)
}

func sentTime(value string) *time.Time {
	parsed, err := mail.ParseDate(value)
	if err != nil {
		return nil
	}
	utc := parsed.UTC()
	return &utc
}

func blocked(code, text string) ports.ParsedEmail {
	return ports.ParsedEmail{
		Attachments:   []ports.ParsedEmailAttachment{},
		BlockedCode:   code,
		SafeErrorText: text,
	}
}

var (
	errMIMEInvalid      = errors.New("invalid MIME")
	errMIMEDepth        = errors.New("MIME depth exceeded")
	errMIMEParts        = errors.New("MIME part limit exceeded")
	errAttachmentLimit  = errors.New("attachment limit exceeded")
	errAttachmentDecode = errors.New("attachment decode failed")
)

func parseErrorCode(err error) string {
	switch {
	case errors.Is(err, errMIMEDepth):
		return "email_mime_depth_exceeded"
	case errors.Is(err, errMIMEParts):
		return "email_mime_part_limit_exceeded"
	case errors.Is(err, errAttachmentLimit):
		return "email_attachment_limit_exceeded"
	case errors.Is(err, errAttachmentDecode):
		// walk 已在附件级消费该错误；保留映射作为防御，当前消息级不再产生此码。
		return "email_attachment_decode_failed"
	default:
		return "email_mime_invalid"
	}
}

func parseErrorText(err error) string {
	switch parseErrorCode(err) {
	case "email_mime_depth_exceeded":
		return "邮件 MIME 嵌套超过 10 层"
	case "email_mime_part_limit_exceeded":
		return "邮件 MIME part 超过 200 个"
	case "email_attachment_limit_exceeded":
		return "邮件附件超过 50 个"
	case "email_attachment_decode_failed":
		return "邮件附件传输编码无法安全解码"
	default:
		return "邮件格式无法解析"
	}
}
