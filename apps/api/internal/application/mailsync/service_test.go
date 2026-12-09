package mailsync

import (
	"strings"
	"testing"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

func TestSafeMessageExplainsUnsafeLogin(t *testing.T) {
	got := safeMessage(ErrMailboxUnsafeLogin, ports.EmailSourceConnection{IMAPHost: "imap.example.invalid", IMAPPort: 993})
	if !strings.Contains(got, "IMAP") || !strings.Contains(got, "授权码") || !strings.Contains(got, "重试") {
		t.Fatalf("unsafe login message = %q", got)
	}
	if strings.Contains(got, "imap.example.invalid") {
		t.Fatalf("message leaked host: %q", got)
	}
}
