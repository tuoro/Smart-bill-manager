package emails

import "testing"

func TestEffectiveAttachmentMIMEResolution(t *testing.T) {
	cases := []struct {
		declared string
		name     string
		want     string
	}{
		{declared: "application/pdf", name: "invoice.pdf", want: "application/pdf"},
		{declared: "image/jpeg", name: "photo.jpg", want: "image/jpeg"},
		{declared: "image/png", name: "logo.png", want: "image/png"},
		{declared: "application/octet-stream", name: "invoice.pdf", want: "application/pdf"},
		{declared: "application/octet-stream", name: "INVOICE.PDF", want: "application/pdf"},
		{declared: "application/octet-stream", name: "电子发票.PDF", want: "application/pdf"},
		{declared: "application/octet-stream", name: "scan.jpeg", want: "image/jpeg"},
		{declared: "application/octet-stream", name: "scan.JPG", want: "image/jpeg"},
		{declared: "application/octet-stream", name: "scan.png", want: "image/png"},
		{declared: "application/octet-stream", name: "scan.webp", want: "image/webp"},
		{declared: "binary/octet-stream", name: "invoice.pdf", want: "application/pdf"},
		{declared: "application/x-download", name: "invoice.PDF", want: "application/pdf"},
		{declared: "application/download", name: "scan.png", want: "image/png"},
		{declared: "application/force-download", name: "scan.jpeg", want: "image/jpeg"},
		{declared: "application/octet-stream", name: "notes.txt", want: ""},
		{declared: "application/octet-stream", name: "invoice", want: ""},
		{declared: "application/octet-stream", name: "archive.pdf.zip", want: ""},
		{declared: "text/plain", name: "invoice.pdf", want: ""},
		{declared: "application/zip", name: "invoice.pdf", want: ""},
	}
	for _, test := range cases {
		if got := effectiveAttachmentMIME(test.declared, test.name); got != test.want {
			t.Fatalf("effectiveAttachmentMIME(%q, %q) = %q, want %q", test.declared, test.name, got, test.want)
		}
	}
}

// 扩展名表只能映射到识别链路接受的类型；否则推断值会被 inspector 拒绝并落成
// attachment_inspection_failed，而不是稳定的 unsupported_attachment_type。
func TestAttachmentMIMEByExtensionOnlyMapsProcessableTypes(t *testing.T) {
	for extension, mime := range attachmentMIMEByExtension {
		if !processableAttachmentMIME(mime) {
			t.Fatalf("extension %q maps to non-processable MIME %q", extension, mime)
		}
	}
}
