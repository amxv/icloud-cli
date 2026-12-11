package icloud

import (
	"context"
	"io"
	"net"
	"sync"

	"github.com/amxv/icloud-cli/internal/blob"
	"github.com/amxv/icloud-cli/internal/transport"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// bodyFetchMessagesPerWorker keeps small pages on the already-open session:
// opening another session costs several round trips, which only pays off
// once a session would otherwise serve a few bodies in a row.
const bodyFetchMessagesPerWorker = 3

// fetchMessageBodies fetches full bodies for uids, spreading them over extra
// read-only sessions on the same mailbox when the page is large enough. The
// primary session is the one the caller already selected. Results keep the
// order of uids.
func (client *Client) fetchMessageBodies(
	ctx context.Context,
	auth transport.AuthRequest,
	mailbox string,
	uidValidity uint32,
	conn net.Conn,
	primary *imapclient.Client,
	uids []imap.UID,
	stager blob.Stager,
	condStore bool,
) ([]transport.FetchedMessage, error) {
	workers := bodyFetchWorkerCount(client.config.BodyFetchWorkers, len(uids))
	if workers <= 1 {
		return fetchInboxMessages(ctx, conn, primary, uids, stager, condStore, client.config.StageTimeout)
	}
	chunks := make([][]imap.UID, workers)
	for index, uid := range uids {
		chunks[index%workers] = append(chunks[index%workers], uid)
	}
	type chunkResult struct {
		messages []transport.FetchedMessage
		err      error
	}
	results := make([]chunkResult, workers)
	var wait sync.WaitGroup
	for index := range chunks {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			if index == 0 {
				messages, err := fetchInboxMessages(ctx, conn, primary, chunks[index], stager, condStore, client.config.StageTimeout)
				results[index] = chunkResult{messages: messages, err: err}
				return
			}
			session, err := client.openRemoteMailbox(ctx, auth, mailbox, uidValidity)
			if err != nil {
				results[index] = chunkResult{err: err}
				return
			}
			defer session.close()
			messages, err := fetchInboxMessages(ctx, session.conn, session.client, chunks[index], stager, session.condStore, client.config.StageTimeout)
			results[index] = chunkResult{messages: messages, err: err}
		}(index)
	}
	wait.Wait()
	var firstErr error
	for _, result := range results {
		if result.err != nil {
			firstErr = result.err
			break
		}
	}
	if firstErr != nil {
		for _, result := range results {
			abortFetched(result.messages)
		}
		return nil, firstErr
	}
	byUID := make(map[uint32]transport.FetchedMessage, len(uids))
	for _, result := range results {
		for _, message := range result.messages {
			byUID[message.UID] = message
		}
	}
	ordered := make([]transport.FetchedMessage, 0, len(uids))
	for _, uid := range uids {
		ordered = append(ordered, byUID[uint32(uid)])
	}
	return ordered, nil
}

func bodyFetchWorkerCount(configured, messages int) int {
	workers := (messages + bodyFetchMessagesPerWorker - 1) / bodyFetchMessagesPerWorker
	return max(1, min(workers, configured))
}

// progressReader reports each successful read so a streaming body fetch
// counts as progress while a large literal is still arriving.
type progressReader struct {
	reader   io.Reader
	progress func()
}

func (reader progressReader) Read(buffer []byte) (int, error) {
	count, err := reader.reader.Read(buffer)
	if count > 0 {
		reader.progress()
	}
	return count, err
}
