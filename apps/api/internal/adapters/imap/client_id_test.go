package imap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/mailsync"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

type scriptedIMAPConfig struct {
	advertiseIDAfterLogin bool
	requireID             bool
	idReply               string
	idNoResponse          bool
	rejectUnsafeLogin     bool
	selectFailure         string
	messages              [][]byte
}

type scriptedIMAPState struct {
	mu         sync.Mutex
	idCommands []string
	commands   []string
}

func (s *scriptedIMAPState) recordID(command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idCommands = append(s.idCommands, command)
}

func (s *scriptedIMAPState) recordCommand(command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, command)
}

func (s *scriptedIMAPState) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.idCommands...)
}

func (s *scriptedIMAPState) commandList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func startScriptedIMAPServer(t *testing.T, cfg scriptedIMAPConfig) (string, int, *scriptedIMAPState) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	state := &scriptedIMAPState{}
	go func() {
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer connection.Close()
				serveScriptedIMAP(connection, cfg, state)
			}()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	address := listener.Addr().(*net.TCPAddr)
	return address.IP.String(), address.Port, state
}

func serveScriptedIMAP(connection net.Conn, cfg scriptedIMAPConfig, state *scriptedIMAPState) {
	_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(connection)
	writer := bufio.NewWriter(connection)
	write := func(format string, arguments ...any) {
		_, _ = fmt.Fprintf(writer, format, arguments...)
		_ = writer.Flush()
	}
	write("* OK scripted IMAP ready\r\n")
	loggedIn := false
	idSeen := false
	selected := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			write("* BAD malformed\r\n")
			continue
		}
		tag := fields[0]
		command := strings.ToUpper(fields[1])
		if command == "UID" && len(fields) >= 3 {
			command = "UID " + strings.ToUpper(fields[2])
		}
		state.recordCommand(command)
		switch command {
		case "CAPABILITY":
			caps := "IMAP4rev1"
			if loggedIn && cfg.advertiseIDAfterLogin {
				caps += " ID"
			}
			write("* CAPABILITY %s\r\n%s OK CAPABILITY completed\r\n", caps, tag)
		case "LOGIN":
			loggedIn = true
			write("%s OK LOGIN completed\r\n", tag)
		case "ID":
			if !loggedIn {
				write("%s BAD ID before LOGIN\r\n", tag)
				continue
			}
			idSeen = true
			state.recordID(line)
			if cfg.idNoResponse {
				continue
			}
			switch cfg.idReply {
			case "bad":
				write("%s BAD ID rejected\r\n", tag)
			case "no":
				write("%s NO ID rejected\r\n", tag)
			default:
				write("* ID (\"name\" \"smart-bill-manager\" \"version\" \"1\")\r\n%s OK ID completed\r\n", tag)
			}
		case "SELECT", "EXAMINE":
			if cfg.selectFailure != "" {
				write("%s NO %s\r\n", tag, cfg.selectFailure)
				continue
			}
			if cfg.rejectUnsafeLogin || (cfg.requireID && !idSeen) {
				write("%s NO SELECT Unsafe Login. Please contact kefu@188.com for help\r\n", tag)
				continue
			}
			selected = true
			write("* FLAGS (\\Answered \\Flagged \\Deleted \\Seen \\Draft)\r\n")
			write("* %d EXISTS\r\n", len(cfg.messages))
			write("* 0 RECENT\r\n")
			write("* OK [UIDVALIDITY 1] UIDs valid\r\n")
			write("* OK [UIDNEXT %d] Predicted next UID\r\n", len(cfg.messages)+1)
			write("* OK [PERMANENTFLAGS (\\Answered \\Flagged \\Deleted \\Seen \\Draft \\*)] Limited\r\n")
			write("%s OK [READ-ONLY] SELECT completed\r\n", tag)
		case "UID SEARCH":
			if !selected {
				write("%s BAD not selected\r\n", tag)
				continue
			}
			if len(cfg.messages) == 0 {
				write("* SEARCH\r\n%s OK SEARCH completed\r\n", tag)
			} else {
				write("* SEARCH 1\r\n%s OK SEARCH completed\r\n", tag)
			}
		case "UID FETCH":
			if !selected || len(cfg.messages) == 0 {
				write("%s BAD no message\r\n", tag)
				continue
			}
			raw := cfg.messages[0]
			write("* 1 FETCH (UID 1 RFC822.SIZE %d INTERNALDATE \"31-Aug-2026 10:20:30 +0800\" BODY[] {%d}\r\n", len(raw), len(raw))
			_, _ = writer.Write(raw)
			write(")\r\n%s OK FETCH completed\r\n", tag)
		case "LOGOUT":
			write("* BYE\r\n%s OK LOGOUT completed\r\n", tag)
			return
		default:
			write("%s BAD unsupported\r\n", tag)
		}
	}
}

func scriptedCredentials(host string, port int) ports.MailboxCredentials {
	return ports.MailboxCredentials{
		Host: host, Port: port, TransportSecurity: "implicit_tls",
		Username: "me@example.invalid", Password: []byte("secret-app-password"),
	}
}

func assertAllowedIDCommand(t *testing.T, command string) {
	t.Helper()
	index := strings.Index(command, " ID ")
	if index < 0 {
		t.Fatalf("ID command = %q", command)
	}
	arguments := command[index+len(" ID "):]
	if arguments != `("name" "smart-bill-manager" "version" "1")` {
		t.Fatalf("ID arguments = %q", arguments)
	}
	for _, forbidden := range []string{"me@example.invalid", "secret-app-password", "127.0.0.1", "tenant"} {
		if strings.Contains(command, forbidden) {
			t.Fatalf("ID command leaked %q: %q", forbidden, command)
		}
	}
}

func TestProbeAndFetchNewSendIDAfterLogin(t *testing.T) {
	raw := rawMail("id-required")
	host, port, state := startScriptedIMAPServer(t, scriptedIMAPConfig{
		advertiseIDAfterLogin: true,
		requireID:             true,
		idReply:               "ok",
		messages:              [][]byte{raw},
	})
	client := &Client{AllowInsecure: true, Now: time.Now}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	credentials := scriptedCredentials(host, port)
	if err := client.Probe(ctx, credentials); err != nil {
		t.Fatalf("probe = %v", err)
	}
	var seen []string
	next, err := client.FetchNew(ctx, credentials, ports.MailboxState{}, 10, func(message ports.MailboxMessage) error {
		seen = append(seen, subjectOf(message.Raw))
		return nil
	})
	if err != nil || len(seen) != 1 || seen[0] != "id-required" || next.UIDValidity != 1 || next.LastUID != 1 {
		t.Fatalf("fetch new seen=%v next=%#v err=%v", seen, next, err)
	}
	ids := state.ids()
	if len(ids) != 2 {
		t.Fatalf("ID commands = %#v, want one per connection", ids)
	}
	for _, command := range ids {
		assertAllowedIDCommand(t, command)
	}
	commands := state.commandList()
	login, id, examine := -1, -1, -1
	for index, command := range commands {
		switch command {
		case "LOGIN":
			if login < 0 {
				login = index
			}
		case "ID":
			if id < 0 {
				id = index
			}
		case "EXAMINE":
			if examine < 0 {
				examine = index
			}
		}
	}
	if login < 0 || id <= login || examine <= id {
		t.Fatalf("command order = %v", commands)
	}
}

func TestProbeSkipsIDWhenNotAdvertised(t *testing.T) {
	host, port, state := startScriptedIMAPServer(t, scriptedIMAPConfig{})
	client := &Client{AllowInsecure: true, Now: time.Now}
	if err := client.Probe(context.Background(), scriptedCredentials(host, port)); err != nil {
		t.Fatalf("probe = %v", err)
	}
	if ids := state.ids(); len(ids) != 0 {
		t.Fatalf("ID commands = %#v, want none", ids)
	}
}

func TestIDFailureDoesNotAffectSelect(t *testing.T) {
	for _, reply := range []string{"bad", "no"} {
		t.Run(reply, func(t *testing.T) {
			host, port, state := startScriptedIMAPServer(t, scriptedIMAPConfig{
				advertiseIDAfterLogin: true,
				requireID:             true,
				idReply:               reply,
			})
			client := &Client{AllowInsecure: true, Now: time.Now}
			if err := client.Probe(context.Background(), scriptedCredentials(host, port)); err != nil {
				t.Fatalf("probe = %v", err)
			}
			if ids := state.ids(); len(ids) != 1 {
				t.Fatalf("ID commands = %#v", ids)
			}
		})
	}
}

func TestIDTimeoutDoesNotBlockSelect(t *testing.T) {
	host, port, state := startScriptedIMAPServer(t, scriptedIMAPConfig{
		advertiseIDAfterLogin: true,
		requireID:             true,
		idNoResponse:          true,
	})
	client := &Client{AllowInsecure: true, HandshakeWait: 20 * time.Millisecond, Now: time.Now}
	if err := client.Probe(context.Background(), scriptedCredentials(host, port)); err != nil {
		t.Fatalf("probe = %v", err)
	}
	if ids := state.ids(); len(ids) != 1 {
		t.Fatalf("ID commands = %#v", ids)
	}
}

func TestNonUnsafeSelectFailureStaysUnreachable(t *testing.T) {
	host, port, _ := startScriptedIMAPServer(t, scriptedIMAPConfig{selectFailure: "Mailbox does not exist"})
	client := &Client{AllowInsecure: true, Now: time.Now}
	err := client.Probe(context.Background(), scriptedCredentials(host, port))
	if !errors.Is(err, mailsync.ErrUnreachable) || errors.Is(err, mailsync.ErrMailboxUnsafeLogin) {
		t.Fatalf("probe error = %v", err)
	}
}

func TestUnsafeLoginSelectErrorStaysSafe(t *testing.T) {
	host, port, _ := startScriptedIMAPServer(t, scriptedIMAPConfig{
		advertiseIDAfterLogin: true,
		rejectUnsafeLogin:     true,
	})
	client := &Client{AllowInsecure: true, Now: time.Now}
	err := client.Probe(context.Background(), scriptedCredentials(host, port))
	if !errors.Is(err, mailsync.ErrMailboxUnsafeLogin) {
		t.Fatalf("probe error = %v", err)
	}
	if strings.Contains(err.Error(), "Unsafe Login") || strings.Contains(err.Error(), "kefu@188.com") {
		t.Fatalf("server text leaked into error: %v", err)
	}
}
