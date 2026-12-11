package icloud

import (
	"context"
	"crypto/tls"
	"errors"
	"mime"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/amxv/icloud-cli/internal/blob"
	"github.com/amxv/icloud-cli/internal/transport"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
)

const (
	incrementalUIDWindow = uint32(256)
	maxUIDScanWindows    = 32
)

func (client *Client) FetchInboxPage(ctx context.Context, auth transport.AuthRequest, request transport.InboxFetchRequest, stager blob.Stager) (transport.InboxPage, error) {
	if stager == nil {
		return transport.InboxPage{}, transport.NewFailure(transport.StageIMAPFetch, transport.FailureConfiguration, false, errors.New("blob stager is required"))
	}
	if request.Limit < 1 || request.Limit > 100 {
		return transport.InboxPage{}, transport.NewFailure(transport.StageIMAPFetch, transport.FailureConfiguration, false, errors.New("message page limit is outside the supported range"))
	}
	if len(request.ReconcileUIDs) > 100 {
		return transport.InboxPage{}, transport.NewFailure(transport.StageIMAPFetch, transport.FailureConfiguration, false, errors.New("reconciliation UID bound exceeds the supported range"))
	}
	mailbox := strings.TrimSpace(request.Mailbox)
	if mailbox == "" {
		mailbox = "INBOX"
	}
	address := net.JoinHostPort(client.config.IMAPHost, client.config.IMAPPort)
	plainConn, err := client.dial(ctx, "tcp", address)
	if err != nil {
		return transport.InboxPage{}, classifyConnectError(err)
	}
	defer plainConn.Close()

	tlsConn := tls.Client(plainConn, client.tlsConfig(client.config.IMAPHost))
	if err := runWithDeadline(ctx, tlsConn, client.config.StageTimeout, tlsConn.Handshake); err != nil {
		return transport.InboxPage{}, classifyFailure(transport.StageTLS, err)
	}
	imapClient := imapclient.New(tlsConn, &imapclient.Options{WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader}})
	defer closeIMAPClient(plainConn, imapClient)
	if err := runWithDeadline(ctx, tlsConn, client.config.StageTimeout, imapClient.WaitGreeting); err != nil {
		return transport.InboxPage{}, classifyFailure(transport.StageIMAPGreeting, err)
	}
	preAuthCaps, err := runValueWithDeadline(ctx, tlsConn, client.config.StageTimeout, func() (imap.CapSet, error) {
		return imapClient.Capability().Wait()
	})
	if err != nil {
		return transport.InboxPage{}, classifyFailure(transport.StageIMAPCapability, err)
	}
	if !preAuthCaps.Has(imap.CapIMAP4rev1) && !preAuthCaps.Has(imap.CapIMAP4rev2) {
		return transport.InboxPage{}, transport.NewFailure(transport.StageIMAPCapability, transport.FailureUnavailable, false, errors.New("required IMAP capability missing"))
	}
	if err := runWithDeadline(ctx, tlsConn, client.config.StageTimeout, func() error {
		return imapClient.Login(auth.Username, string(auth.Password)).Wait()
	}); err != nil {
		return transport.InboxPage{}, classifyAuthenticationFailure(transport.StageIMAPAuth, err)
	}
	postAuthCaps, err := runValueWithDeadline(ctx, tlsConn, client.config.StageTimeout, func() (imap.CapSet, error) {
		return imapClient.Capability().Wait()
	})
	if err != nil {
		return transport.InboxPage{}, classifyFailure(transport.StageIMAPCapability, err)
	}
	condStore := postAuthCaps.Has(imap.CapCondStore)

	selected, err := runValueWithDeadline(ctx, tlsConn, client.config.StageTimeout, func() (*imap.SelectData, error) {
		return imapClient.Select(mailbox, &imap.SelectOptions{ReadOnly: true, CondStore: condStore}).Wait()
	})
	if err != nil {
		return transport.InboxPage{}, classifyFailure(transport.StageIMAPSelect, err)
	}
	if request.ExpectedUIDValidity != 0 && request.ExpectedUIDValidity != selected.UIDValidity {
		return transport.InboxPage{}, &transport.UIDValidityError{Expected: request.ExpectedUIDValidity, Observed: selected.UIDValidity}
	}

	selection, err := selectInboxUIDs(ctx, tlsConn, imapClient, selected, request, client.config.StageTimeout)
	if err != nil {
		return transport.InboxPage{}, err
	}
	messages, err := client.fetchMessageBodies(ctx, auth, mailbox, selected.UIDValidity, tlsConn, imapClient, selection.UIDs, stager, condStore)
	if err != nil {
		return transport.InboxPage{}, err
	}
	reconcileUIDs, err := normalizeReconcileUIDs(request.ReconcileUIDs, selection.UIDs)
	if err != nil {
		abortFetched(messages)
		return transport.InboxPage{}, transport.NewFailure(transport.StageIMAPFetch, transport.FailureConfiguration, false, err)
	}
	locationStates, err := fetchLocationStates(ctx, tlsConn, imapClient, reconcileUIDs, condStore, client.config.StageTimeout)
	if err != nil {
		abortFetched(messages)
		return transport.InboxPage{}, err
	}
	if err := runWithDeadline(ctx, tlsConn, client.config.StageTimeout, func() error {
		return imapClient.Logout().Wait()
	}); err != nil {
		abortFetched(messages)
		return transport.InboxPage{}, classifyFailure(transport.StageIMAPLogout, err)
	}
	return transport.InboxPage{
		Mailbox:          mailbox,
		UIDValidity:      selected.UIDValidity,
		LastCommittedUID: selection.LastCommittedUID,
		LastScannedUID:   selection.LastScannedUID,
		MoreAvailable:    selection.MoreAvailable,
		CatchUp:          selection.CatchUp,
		Bootstrap:        request.Bootstrap,
		Messages:         messages,
		LocationStates:   locationStates,
	}, nil
}

type inboxUIDSelection struct {
	UIDs             []imap.UID
	LastCommittedUID uint32
	LastScannedUID   uint32
	MoreAvailable    bool
	CatchUp          bool
}

func selectInboxUIDs(ctx context.Context, conn net.Conn, client *imapclient.Client, selected *imap.SelectData, request transport.InboxFetchRequest, timeout time.Duration) (inboxUIDSelection, error) {
	if request.Bootstrap {
		if request.TailOnlyBootstrap {
			tail := uidTail(selected.UIDNext)
			return inboxUIDSelection{LastCommittedUID: tail, LastScannedUID: tail}, nil
		}
		return selectBootstrapUIDs(ctx, conn, client, selected, request.Limit, timeout)
	}
	remoteTail := uidTail(selected.UIDNext)
	lastCommitted := request.LastCommittedUID
	lastScanned := request.LastScannedUID
	if lastScanned < lastCommitted {
		lastScanned = lastCommitted
	}
	if remoteTail <= lastScanned {
		return inboxUIDSelection{LastCommittedUID: lastCommitted, LastScannedUID: lastScanned}, nil
	}
	uidSet := imap.UIDSet{}
	uidSet.AddRange(imap.UID(lastScanned+1), imap.UID(remoteTail))
	result, err := runValueWithDeadline(ctx, conn, timeout, func() (*imap.SearchData, error) {
		return client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{uidSet}}, nil).Wait()
	})
	if err != nil {
		return inboxUIDSelection{}, classifyFailure(transport.StageIMAPSearch, err)
	}
	selection, err := planCatchUp(result.AllUIDs(), request.SkipUIDs, request.Limit, lastCommitted, lastScanned, remoteTail)
	if err != nil {
		return inboxUIDSelection{}, transport.NewFailure(transport.StageIMAPSearch, transport.FailureUnavailable, false, err)
	}
	return selection, nil
}

// planCatchUp chooses the next page above the forward frontier. When more
// than one page of uncached mail is waiting, it takes the newest page and
// leaves the frontier where it is, so recent mail lands first and the gap
// fills newest-to-oldest on later pages. Once the rest fits in one page it
// takes all of it and moves the frontier to the scanned tail. UIDs in skip
// are already cached above the frontier and are never fetched again.
func planCatchUp(discovered []imap.UID, skip []uint32, limit int, lastCommitted, lastScanned, tail uint32) (inboxUIDSelection, error) {
	if limit < 1 || tail <= lastScanned {
		return inboxUIDSelection{}, errors.New("invalid catch-up window")
	}
	uids := append([]imap.UID(nil), discovered...)
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	cached := make(map[uint32]struct{}, len(skip))
	for _, uid := range skip {
		cached[uid] = struct{}{}
	}
	pending := make([]imap.UID, 0, len(uids))
	var previous, highest uint32
	for _, uid := range uids {
		numeric := uint32(uid)
		if numeric <= lastScanned || numeric > tail {
			return inboxUIDSelection{}, errors.New("provider returned a UID outside the requested bounded range")
		}
		if previous != 0 && numeric <= previous {
			return inboxUIDSelection{}, errors.New("provider returned duplicate or unsorted UIDs")
		}
		previous, highest = numeric, numeric
		if _, ok := cached[numeric]; ok {
			continue
		}
		pending = append(pending, uid)
	}
	if len(pending) > limit {
		return inboxUIDSelection{
			UIDs:             pending[len(pending)-limit:],
			LastCommittedUID: lastCommitted,
			LastScannedUID:   lastScanned,
			MoreAvailable:    true,
			CatchUp:          true,
		}, nil
	}
	if highest > lastCommitted {
		lastCommitted = highest
	}
	return inboxUIDSelection{UIDs: pending, LastCommittedUID: lastCommitted, LastScannedUID: tail}, nil
}

func selectBootstrapUIDs(ctx context.Context, conn net.Conn, client *imapclient.Client, selected *imap.SelectData, limit int, timeout time.Duration) (inboxUIDSelection, error) {
	remoteTail := uidTail(selected.UIDNext)
	if selected.NumMessages == 0 {
		return inboxUIDSelection{LastScannedUID: remoteTail}, nil
	}
	start := uint32(1)
	if selected.NumMessages > uint32(limit) {
		start = selected.NumMessages - uint32(limit) + 1
	}
	sequenceSet := imap.SeqSet{}
	sequenceSet.AddRange(start, selected.NumMessages)
	buffers, err := runValueWithDeadline(ctx, conn, timeout, func() ([]*imapclient.FetchMessageBuffer, error) {
		return client.Fetch(sequenceSet, &imap.FetchOptions{UID: true}).Collect()
	})
	if err != nil {
		return inboxUIDSelection{}, classifyFailure(transport.StageIMAPFetch, err)
	}
	uids := make([]imap.UID, 0, len(buffers))
	for _, buffer := range buffers {
		if buffer != nil && buffer.UID != 0 {
			uids = append(uids, buffer.UID)
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	if len(uids) == 0 {
		return inboxUIDSelection{}, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, false, errors.New("provider returned no UIDs for the current Inbox tail"))
	}
	for index := 1; index < len(uids); index++ {
		if uids[index] <= uids[index-1] {
			return inboxUIDSelection{}, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, false, errors.New("provider returned duplicate bootstrap UIDs"))
		}
	}
	last := uint32(uids[len(uids)-1])
	return inboxUIDSelection{UIDs: uids, LastCommittedUID: last, LastScannedUID: last, MoreAvailable: last < remoteTail}, nil
}

func fetchInboxMessages(ctx context.Context, conn net.Conn, client *imapclient.Client, uids []imap.UID, stager blob.Stager, condStore bool, timeout time.Duration) ([]transport.FetchedMessage, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	uidSet := imap.UIDSetNum(uids...)
	section := &imap.FetchItemBodySection{Peek: true}
	messages, err := runValueWithIdleDeadline(ctx, conn, timeout, func(progress func()) ([]transport.FetchedMessage, error) {
		var fetched []transport.FetchedMessage
		completed := false
		defer func() {
			if !completed {
				abortFetched(fetched)
			}
		}()
		command := client.Fetch(uidSet, &imap.FetchOptions{
			UID:          true,
			Envelope:     true,
			Flags:        true,
			ModSeq:       condStore,
			InternalDate: true,
			RFC822Size:   true,
			BodySection:  []*imap.FetchItemBodySection{section},
		})
		closeCommand := func(cause error) error {
			closeErr := command.Close()
			if cause != nil {
				return cause
			}
			return closeErr
		}
		for data := command.Next(); data != nil; data = command.Next() {
			message := transport.FetchedMessage{}
			for item := data.Next(); item != nil; item = data.Next() {
				switch value := item.(type) {
				case imapclient.FetchItemDataUID:
					message.UID = uint32(value.UID)
				case imapclient.FetchItemDataFlags:
					message.Flags = make([]string, 0, len(value.Flags))
					for _, flag := range value.Flags {
						message.Flags = append(message.Flags, string(flag))
					}
				case imapclient.FetchItemDataInternalDate:
					message.InternalDate = value.Time.UTC()
				case imapclient.FetchItemDataRFC822Size:
					message.RFC822Size = value.Size
				case imapclient.FetchItemDataModSeq:
					message.ModSequence = value.ModSeq
				case imapclient.FetchItemDataEnvelope:
					message.Envelope = convertEnvelope(value.Envelope)
				case imapclient.FetchItemDataBodySection:
					if value.Literal == nil {
						return nil, closeCommand(errors.New("provider returned an empty raw message literal"))
					}
					if message.Raw != nil {
						_ = message.Raw.Abort()
						return nil, closeCommand(errors.New("provider returned duplicate raw message data"))
					}
					staged, err := stager.Stage(ctx, progressReader{reader: value.Literal, progress: progress}, message.RFC822Size)
					if err != nil {
						return nil, closeCommand(err)
					}
					message.Raw = staged
				}
			}
			if message.UID == 0 || message.Raw == nil {
				if message.Raw != nil {
					_ = message.Raw.Abort()
				}
				return nil, closeCommand(errors.New("provider omitted required UID or raw message data"))
			}
			fetched = append(fetched, message)
			progress()
		}
		if err := closeCommand(nil); err != nil {
			return nil, err
		}
		completed = true
		return fetched, nil
	})
	if err != nil {
		return nil, classifyFailure(transport.StageIMAPFetch, err)
	}
	byUID := make(map[uint32]transport.FetchedMessage, len(messages))
	for _, message := range messages {
		if _, exists := byUID[message.UID]; exists {
			abortFetched(messages)
			return nil, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, false, errors.New("provider returned a duplicate UID"))
		}
		byUID[message.UID] = message
	}
	ordered := make([]transport.FetchedMessage, 0, len(uids))
	for _, uid := range uids {
		message, exists := byUID[uint32(uid)]
		if !exists {
			abortFetched(messages)
			return nil, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, true, errors.New("provider omitted a selected UID"))
		}
		ordered = append(ordered, message)
	}
	return ordered, nil
}

func normalizeReconcileUIDs(values []uint32, fetched []imap.UID) ([]imap.UID, error) {
	excluded := make(map[uint32]struct{}, len(fetched))
	for _, uid := range fetched {
		excluded[uint32(uid)] = struct{}{}
	}
	seen := make(map[uint32]struct{}, len(values))
	result := make([]imap.UID, 0, len(values))
	for _, uid := range values {
		if uid == 0 {
			return nil, errors.New("reconciliation UID cannot be zero")
		}
		if _, skip := excluded[uid]; skip {
			continue
		}
		if _, duplicate := seen[uid]; duplicate {
			return nil, errors.New("reconciliation UID cannot be duplicated")
		}
		seen[uid] = struct{}{}
		result = append(result, imap.UID(uid))
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, nil
}

func fetchLocationStates(ctx context.Context, conn net.Conn, client *imapclient.Client, uids []imap.UID, condStore bool, timeout time.Duration) ([]transport.LocationState, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	uidSet := imap.UIDSetNum(uids...)
	buffers, err := runValueWithDeadline(ctx, conn, timeout, func() ([]*imapclient.FetchMessageBuffer, error) {
		return client.Fetch(uidSet, &imap.FetchOptions{UID: true, Flags: true, ModSeq: condStore}).Collect()
	})
	if err != nil {
		return nil, classifyFailure(transport.StageIMAPFetch, err)
	}
	wanted := make(map[uint32]struct{}, len(uids))
	for _, uid := range uids {
		wanted[uint32(uid)] = struct{}{}
	}
	byUID := make(map[uint32]transport.LocationState, len(buffers))
	for _, buffer := range buffers {
		if buffer == nil || buffer.UID == 0 {
			return nil, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, false, errors.New("provider omitted a reconciled UID"))
		}
		uid := uint32(buffer.UID)
		if _, expected := wanted[uid]; !expected {
			return nil, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, false, errors.New("provider returned an unexpected reconciled UID"))
		}
		if _, duplicate := byUID[uid]; duplicate {
			return nil, transport.NewFailure(transport.StageIMAPFetch, transport.FailureUnavailable, false, errors.New("provider returned a duplicate reconciled UID"))
		}
		flags := make([]string, 0, len(buffer.Flags))
		for _, flag := range buffer.Flags {
			flags = append(flags, string(flag))
		}
		byUID[uid] = transport.LocationState{UID: uid, Flags: flags, ModSequence: buffer.ModSeq, Present: true}
	}
	result := make([]transport.LocationState, 0, len(uids))
	for _, uid := range uids {
		state, exists := byUID[uint32(uid)]
		if !exists {
			state = transport.LocationState{UID: uint32(uid), Present: false}
		}
		result = append(result, state)
	}
	return result, nil
}

func convertEnvelope(value *imap.Envelope) transport.MessageEnvelope {
	if value == nil {
		return transport.MessageEnvelope{}
	}
	return transport.MessageEnvelope{
		Date:      value.Date.UTC(),
		Subject:   value.Subject,
		From:      convertEnvelopeAddresses(value.From),
		ReplyTo:   convertEnvelopeAddresses(value.ReplyTo),
		To:        convertEnvelopeAddresses(value.To),
		CC:        convertEnvelopeAddresses(value.Cc),
		BCC:       convertEnvelopeAddresses(value.Bcc),
		InReplyTo: append([]string(nil), value.InReplyTo...),
		MessageID: value.MessageID,
	}
}

func convertEnvelopeAddresses(values []imap.Address) []transport.EnvelopeAddress {
	result := make([]transport.EnvelopeAddress, 0, len(values))
	for _, value := range values {
		if address := strings.TrimSpace(value.Addr()); address != "" {
			result = append(result, transport.EnvelopeAddress{Name: strings.TrimSpace(value.Name), Email: address})
		}
	}
	return result
}

func abortFetched(messages []transport.FetchedMessage) {
	for _, message := range messages {
		if message.Raw != nil {
			_ = message.Raw.Abort()
		}
	}
}

func uidTail(next imap.UID) uint32 {
	if next <= 1 {
		return 0
	}
	return uint32(next - 1)
}
