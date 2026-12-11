package icloud

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/amxv/icloud-cli/internal/blob"
	"github.com/amxv/icloud-cli/internal/transport"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func TestPlanCatchUpTakesAllPendingWhenItFitsOnePage(t *testing.T) {
	selection, err := planCatchUp([]imap.UID{21, 23, 22}, nil, 20, 20, 20, 30)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selection.UIDs, []imap.UID{21, 22, 23}) || selection.LastCommittedUID != 23 || selection.LastScannedUID != 30 || selection.MoreAvailable || selection.CatchUp {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestPlanCatchUpFetchesNewestPageFirstWithoutMovingFrontier(t *testing.T) {
	selection, err := planCatchUp([]imap.UID{11, 12, 13, 14, 15}, nil, 2, 10, 10, 15)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selection.UIDs, []imap.UID{14, 15}) || selection.LastCommittedUID != 10 || selection.LastScannedUID != 10 || !selection.MoreAvailable || !selection.CatchUp {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestPlanCatchUpSkipsCachedUIDsAndAdvancesPastThem(t *testing.T) {
	selection, err := planCatchUp([]imap.UID{11, 12, 13, 14, 15}, []uint32{14, 15}, 2, 10, 10, 15)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selection.UIDs, []imap.UID{12, 13}) || !selection.CatchUp {
		t.Fatalf("newest uncached page = %+v", selection)
	}
	selection, err = planCatchUp([]imap.UID{11, 12, 13, 14, 15}, []uint32{12, 13, 14, 15}, 2, 10, 10, 15)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(selection.UIDs, []imap.UID{11}) || selection.LastCommittedUID != 15 || selection.LastScannedUID != 15 || selection.MoreAvailable || selection.CatchUp {
		t.Fatalf("final page = %+v", selection)
	}
}

func TestPlanCatchUpTracksEmptyGap(t *testing.T) {
	selection, err := planCatchUp(nil, nil, 20, 900, 1000, 1256)
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.UIDs) != 0 || selection.LastCommittedUID != 900 || selection.LastScannedUID != 1256 || selection.MoreAvailable {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestPlanCatchUpRejectsOutOfRangeAndDuplicateProviderUIDs(t *testing.T) {
	if _, err := planCatchUp([]imap.UID{300}, nil, 20, 0, 0, 256); err == nil {
		t.Fatal("expected bounded-range error")
	}
	if _, err := planCatchUp([]imap.UID{21, 21}, nil, 20, 20, 20, 256); err == nil {
		t.Fatal("expected duplicate UID error")
	}
}

func TestFetchInboxPageAgainstMemoryIMAPServer(t *testing.T) {
	const (
		username = "fixture-user"
		password = "fixture-password"
	)
	memServer := imapmemserver.New()
	user := imapmemserver.NewUser(username, password)
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	fixtures := []string{
		rawSyncFixture("fixture-1@example.test", "First"),
		rawSyncFixture("fixture-2@example.test", "Second"),
		rawSyncFixture("fixture-3@example.test", "Third"),
	}
	for index, raw := range fixtures {
		_, err := user.Append("INBOX", &literalReader{Reader: strings.NewReader(raw), size: int64(len(raw))}, &imap.AppendOptions{
			Time:  time.Date(2026, 8, 6, 1, index, 0, 0, time.UTC),
			Flags: []imap.Flag{imap.FlagFlagged},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	memServer.AddUser(user)

	certificate := newTestCertificate(t)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memServer.NewSession(), nil, nil
		},
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate.certificate}, MinVersion: tls.VersionTLS12},
		Caps:      imap.CapSet{imap.CapIMAP4rev1: {}},
	})
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLSConfig(certificate))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	client := New(Config{
		IMAPHost:     "127.0.0.1",
		IMAPPort:     port,
		StageTimeout: 2 * time.Second,
		TLSConfig:    &tls.Config{RootCAs: certificate.pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
	})
	page, err := client.FetchInboxPage(context.Background(), transport.AuthRequest{
		Username: username,
		Password: []byte(password),
	}, transport.InboxFetchRequest{Mailbox: "INBOX", Bootstrap: true, Limit: 2}, blob.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer abortFetched(page.Messages)
	if page.UIDValidity != 1 || !page.Bootstrap || page.MoreAvailable || page.LastCommittedUID != 3 || page.LastScannedUID != 3 {
		t.Fatalf("page = %+v", page)
	}
	if len(page.Messages) != 2 || page.Messages[0].UID != 2 || page.Messages[1].UID != 3 {
		t.Fatalf("message UIDs = %+v", page.Messages)
	}
	for index, message := range page.Messages {
		if !slices.Contains(message.Flags, `\Flagged`) || message.Raw == nil || message.RFC822Size == 0 {
			t.Fatalf("message %d = %+v", index, message)
		}
		reader, err := message.Raw.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		closeErr := reader.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), fixtures[index+1]) {
			t.Fatalf("raw message %d did not match fixture", index)
		}
	}

	tailOnly, err := client.FetchInboxPage(context.Background(), transport.AuthRequest{
		Username: username,
		Password: []byte(password),
	}, transport.InboxFetchRequest{
		Mailbox: "INBOX", Bootstrap: true, TailOnlyBootstrap: true, Limit: 2,
	}, blob.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if !tailOnly.Bootstrap || len(tailOnly.Messages) != 0 || tailOnly.MoreAvailable ||
		tailOnly.LastCommittedUID != 3 || tailOnly.LastScannedUID != 3 {
		t.Fatalf("tail-only bootstrap = %+v", tailOnly)
	}
}

func TestReconcileAndUpdateFlagsAgainstMemoryIMAPServer(t *testing.T) {
	const (
		username = "state-user"
		password = "state-password"
	)
	memServer := imapmemserver.New()
	user := imapmemserver.NewUser(username, password)
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	raw := rawSyncFixture("state-1@example.test", "State fixture")
	if _, err := user.Append("INBOX", &literalReader{Reader: strings.NewReader(raw), size: int64(len(raw))}, &imap.AppendOptions{
		Time: time.Date(2026, 8, 6, 1, 30, 0, 0, time.UTC),
		Flags: []imap.Flag{
			imap.FlagSeen, imap.FlagFlagged, imap.FlagAnswered, imap.FlagDraft,
			imap.Flag("$Forwarded"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	memServer.AddUser(user)
	certificate := newTestCertificate(t)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memServer.NewSession(), nil, nil
		},
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate.certificate}, MinVersion: tls.VersionTLS12},
		Caps:      imap.CapSet{imap.CapIMAP4rev1: {}},
	})
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLSConfig(certificate))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	client := New(Config{
		IMAPHost: "127.0.0.1", IMAPPort: port, StageTimeout: 2 * time.Second,
		TLSConfig: &tls.Config{RootCAs: certificate.pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
	})
	auth := transport.AuthRequest{Username: username, Password: []byte(password)}
	page, err := client.FetchInboxPage(context.Background(), auth, transport.InboxFetchRequest{
		Mailbox: "INBOX", Bootstrap: true, Limit: 20,
	}, blob.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer abortFetched(page.Messages)
	if len(page.Messages) != 1 || !slices.Contains(page.Messages[0].Flags, `\Seen`) ||
		!slices.Contains(page.Messages[0].Flags, `\Flagged`) || !slices.Contains(page.Messages[0].Flags, `$Forwarded`) {
		t.Fatalf("initial flags = %+v", page.Messages)
	}
	result, err := client.UpdateFlags(context.Background(), auth, transport.FlagMutationRequest{
		Mailbox: "INBOX", ExpectedUIDValidity: page.UIDValidity, UID: 1,
		Flag: `\Seen`, Add: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Present || slices.Contains(result.Flags, `\Seen`) || !slices.Contains(result.Flags, `\Flagged`) || !slices.Contains(result.Flags, `$Forwarded`) {
		t.Fatalf("STORE result = %+v", result)
	}
	removedAnswer, err := client.UpdateFlags(context.Background(), auth, transport.FlagMutationRequest{
		Mailbox: "INBOX", ExpectedUIDValidity: page.UIDValidity, UID: 1,
		Flag: `\Answered`, Add: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(removedAnswer.Flags, `\Answered`) || !slices.Contains(removedAnswer.Flags, `$Forwarded`) {
		t.Fatalf("remove Answered result = %+v", removedAnswer)
	}
	answered, err := client.UpdateFlags(context.Background(), auth, transport.FlagMutationRequest{
		Mailbox: "INBOX", ExpectedUIDValidity: page.UIDValidity, UID: 1,
		Flag: `\Answered`, Add: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !answered.Present || !slices.Contains(answered.Flags, `\Answered`) || !slices.Contains(answered.Flags, `\Flagged`) || !slices.Contains(answered.Flags, `$Forwarded`) {
		t.Fatalf("add Answered result = %+v", answered)
	}
	reconciled, err := client.FetchInboxPage(context.Background(), auth, transport.InboxFetchRequest{
		Mailbox: "INBOX", ExpectedUIDValidity: page.UIDValidity,
		LastCommittedUID: 1, LastScannedUID: 1, Limit: 20,
		ReconcileUIDs: []uint32{1},
	}, blob.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer abortFetched(reconciled.Messages)
	if len(reconciled.Messages) != 0 || len(reconciled.LocationStates) != 1 ||
		!reconciled.LocationStates[0].Present || slices.Contains(reconciled.LocationStates[0].Flags, `\Seen`) {
		t.Fatalf("reconciled page = %+v", reconciled)
	}
}

func TestUpdateFlagsTimesOutAtStoreAndDoesNotSearch(t *testing.T) {
	server := newIMAPServer(t, imapServerOptions{AuthOK: true, UIDValidity: 77, StallUIDStore: true})
	defer server.Close()
	client := New(Config{
		IMAPHost: "127.0.0.1", IMAPPort: server.Port(), StageTimeout: 40 * time.Millisecond,
		TLSConfig: server.ClientTLSConfig(),
	})
	_, err := client.UpdateFlags(context.Background(), transport.AuthRequest{
		Username: "owner", Password: []byte("synthetic"),
	}, transport.FlagMutationRequest{
		Mailbox: "INBOX", ExpectedUIDValidity: 77, UID: 1,
		Flag: `\Answered`, Add: true,
	})
	assertFailure(t, err, transport.StageTimeout, transport.FailureUnavailable)
	commands := strings.Join(server.Commands(), ",")
	if !strings.Contains(commands, "UID") || strings.Contains(commands, "SEARCH") || strings.Contains(commands, "APPEND") || strings.Contains(commands, "COPY") {
		t.Fatalf("mutation commands = %q", commands)
	}
}

func TestUpdateFlagsReturnsCurrentStateAfterConditionalStoreConflict(t *testing.T) {
	server := newIMAPServer(t, imapServerOptions{
		AuthOK: true, UIDValidity: 77, CondStore: true, ConditionalStoreConflict: true,
	})
	defer server.Close()
	client := New(Config{
		IMAPHost: "127.0.0.1", IMAPPort: server.Port(), StageTimeout: time.Second,
		TLSConfig: server.ClientTLSConfig(),
	})
	result, err := client.UpdateFlags(context.Background(), transport.AuthRequest{
		Username: "owner", Password: []byte("synthetic"),
	}, transport.FlagMutationRequest{
		Mailbox: "INBOX", ExpectedUIDValidity: 77, UID: 1,
		ExpectedModSequence: 10, Flag: `\Answered`, Add: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Present || result.ModSequence != 12 || slices.Contains(result.Flags, `\Answered`) ||
		!slices.Contains(result.Flags, `\Flagged`) || !slices.Contains(result.Flags, `$Remote`) {
		t.Fatalf("conditional conflict state = %+v", result)
	}
	commands := strings.Join(server.Commands(), ",")
	if strings.Contains(commands, "SEARCH") || !strings.Contains(commands, "UID") {
		t.Fatalf("conditional conflict commands = %q", commands)
	}
}

type literalReader struct {
	io.Reader
	size int64
}

func (reader *literalReader) Size() int64 { return reader.size }

func serverTLSConfig(certificate testCertificate) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{certificate.certificate}, MinVersion: tls.VersionTLS12}
}

func rawSyncFixture(messageID, subject string) string {
	return strings.Join([]string{
		"From: Fixture Sender <sender@example.test>",
		"To: fixture-user@example.test",
		"Date: Wed, 05 Aug 2026 20:00:00 +0000",
		"Message-ID: <" + messageID + ">",
		"Subject: " + subject,
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Synthetic memory-server body for " + messageID,
	}, "\r\n")
}
