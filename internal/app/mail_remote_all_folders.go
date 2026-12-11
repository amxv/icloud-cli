package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/amxv/icloud-cli/internal/account"
	"github.com/amxv/icloud-cli/internal/cli"
	"github.com/amxv/icloud-cli/internal/folder"
	maildomain "github.com/amxv/icloud-cli/internal/mail"
	"github.com/amxv/icloud-cli/internal/store"
	"github.com/amxv/icloud-cli/internal/transport"
)

const (
	// maxRemoteProviderCallsPerInvocation is a safety ceiling; the command's
	// time budget normally ends an all-folder search first.
	maxRemoteProviderCallsPerInvocation = 256
	// remoteSearchParallelFolders bounds concurrent per-folder IMAP sessions.
	remoteSearchParallelFolders = 8
	// remoteSearchReserve is kept back from the command deadline so the
	// search can stop cleanly and hand back a cursor instead of timing out.
	remoteSearchReserve = 4 * time.Second
)

type allFolderRemoteSearchWork struct {
	providerCalls  int
	searchCalls    int
	summaryFetches int
	candidateUIDs  int
	contacted      map[string]struct{}
	summaries      map[remoteSearchHeadKey]transport.RemoteMessageSummary
	// queued holds matches a folder search returned beyond its current head,
	// newest first, so the merge can advance without another provider call.
	queued map[string][]transport.RemoteMessageSummary
}

func newAllFolderRemoteSearchWork() *allFolderRemoteSearchWork {
	return &allFolderRemoteSearchWork{
		contacted: make(map[string]struct{}),
		summaries: make(map[remoteSearchHeadKey]transport.RemoteMessageSummary),
		queued:    make(map[string][]transport.RemoteMessageSummary),
	}
}

// remoteSearchHasBudget reports whether another provider round trip fits in
// the command's time budget and the per-invocation safety ceiling.
func remoteSearchHasBudget(ctx context.Context, work *allFolderRemoteSearchWork) bool {
	if work.providerCalls >= maxRemoteProviderCallsPerInvocation || ctx.Err() != nil {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < remoteSearchReserve {
		return false
	}
	return true
}

func (commands accountCommands) mailRemoteSearchAllFolders(
	ctx context.Context,
	state *store.Store,
	accountValue account.Account,
	password []byte,
	criteria transport.RemoteSearchCriteria,
	queryHash string,
	options maildomain.SearchOptions,
) (maildomain.RemoteSearchPage, error) {
	folderSignature, folderCount, err := remoteSelectableFolderSignature(ctx, state, accountValue.ID)
	if err != nil {
		return maildomain.RemoteSearchPage{}, err
	}
	if folderCount == 0 {
		return maildomain.RemoteSearchPage{}, cli.NewAppError(cli.ErrorNotFound, "no current selectable folders are available for remote search", false)
	}
	if folderCount > maxRemoteSelectableFolders {
		return maildomain.RemoteSearchPage{}, cli.NewAppError(cli.ErrorUsage, fmt.Sprintf("all-folder remote search supports at most %d current selectable folders", maxRemoteSelectableFolders), false)
	}

	cursor := maildomain.RemoteSearchCursor{
		Version: 2, AccountID: accountValue.ID, QueryHash: queryHash, Limit: options.Limit,
		AllFolders: true, FolderSignature: folderSignature, FolderCount: folderCount,
	}
	if encodedCursor := strings.TrimSpace(options.Cursor); encodedCursor != "" {
		decoded, decodeErr := maildomain.DecodeRemoteSearchCursor(encodedCursor)
		if decodeErr != nil {
			return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorUsage, "remote search cursor is invalid; use next_cursor from the same remote query", false, decodeErr)
		}
		if !decoded.AllFolders || decoded.Version != 2 {
			return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorConflict, "remote search cursor belongs to a one-folder search", false, maildomain.ErrStaleRemoteSearchCursor)
		}
		if decoded.AccountID != accountValue.ID {
			return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorConflict, "remote search cursor belongs to another account", false, maildomain.ErrStaleRemoteSearchCursor)
		}
		if decoded.QueryHash != queryHash {
			return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorConflict, "remote search cursor belongs to a different query or filter set", false, maildomain.ErrStaleRemoteSearchCursor)
		}
		if decoded.Limit != options.Limit {
			return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorConflict, "remote search cursor belongs to a different result limit", false, maildomain.ErrStaleRemoteSearchCursor)
		}
		if decoded.FolderCount != folderCount || decoded.FolderSignature != folderSignature {
			return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorConflict, "remote search cursor is stale because the selectable folder set or mailbox identity changed", false, maildomain.ErrStaleRemoteSearchCursor)
		}
		cursor = decoded
	}

	work := newAllFolderRemoteSearchWork()
	for !cursor.InventoryComplete && remoteSearchHasBudget(ctx, work) {
		if err := commands.seedRemoteSearchFolders(ctx, state, accountValue, password, criteria, options.Limit, &cursor, work); err != nil {
			return maildomain.RemoteSearchPage{}, err
		}
	}
	if !cursor.InventoryComplete {
		return encodeAllFolderRemoteSearchPage(cursor, nil, work)
	}
	if err := commands.fillMissingRemoteSearchHeads(ctx, state, accountValue, password, criteria, options.Limit, &cursor, work); err != nil {
		return maildomain.RemoteSearchPage{}, err
	}
	if !allRemoteSearchFoldersReady(cursor.Folders) {
		return encodeAllFolderRemoteSearchPage(cursor, nil, work)
	}

	hits := make([]maildomain.RemoteSearchHit, 0, options.Limit)
	for len(hits) < options.Limit {
		index := newestRemoteSearchHeadIndex(cursor.Folders)
		if index < 0 {
			break
		}
		folderState := &cursor.Folders[index]
		folderValue, resolveErr := resolveRemoteCursorFolder(ctx, state, accountValue.ID, *folderState)
		if resolveErr != nil {
			return maildomain.RemoteSearchPage{}, resolveErr
		}
		head := *folderState.Head
		key := remoteSearchHeadKey{folderID: folderState.FolderID, uid: head.UID}
		summary, ok := work.summaries[key]
		if !ok {
			if !remoteSearchHasBudget(ctx, work) {
				break
			}
			result, fetchErr := commands.fetchRemoteSummary(ctx, accountValue, password, folderValue, maildomain.RemoteReference{
				AccountID: accountValue.ID, FolderID: folderState.FolderID, UIDValidity: folderState.UIDValidity, UID: head.UID,
			})
			if fetchErr != nil {
				return maildomain.RemoteSearchPage{}, fetchErr
			}
			work.summaryFetches++
			work.providerCalls++
			work.contacted[folderState.FolderID] = struct{}{}
			if result.UIDValidity != folderState.UIDValidity || result.Message.UID != head.UID || !result.Message.InternalDate.UTC().Equal(head.InternalDate.UTC()) {
				return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorConflict, "remote search cursor is stale because a buffered merge head changed", false, maildomain.ErrStaleRemoteSearchCursor)
			}
			summary = result.Message
		}
		hit, hitErr := commands.remoteSearchHit(ctx, state, accountValue.ID, folderValue, folderState.UIDValidity, summary, options)
		if hitErr != nil {
			return maildomain.RemoteSearchPage{}, hitErr
		}
		hits = append(hits, hit)
		delete(work.summaries, key)
		folderState.Head = nil
		if folderState.NextUID == 0 && len(folderState.PendingUIDs) == 0 {
			folderState.Done = true
			continue
		}
		if promoteQueuedRemoteSearchHead(folderState, work) {
			continue
		}
		if len(hits) >= options.Limit || !remoteSearchHasBudget(ctx, work) {
			break
		}
		// Refill the folder until it has a head again (a sparse scan can come
		// back with no match yet). Until then no other folder's head is known
		// to be the newest, so the merge must not continue without it.
		folderValue.UIDValidity = folderState.UIDValidity
		for !folderState.Done && folderState.Head == nil && remoteSearchHasBudget(ctx, work) {
			page, searchErr := commands.searchRemoteFolder(ctx, accountValue, password, folderValue, criteria, options.Limit, folderState.NextUID, folderState.PendingUIDs)
			if searchErr != nil {
				return maildomain.RemoteSearchPage{}, searchErr
			}
			if err := applyRemoteSearchFolderPage(folderValue.ID, criteria, page, folderState, work); err != nil {
				return maildomain.RemoteSearchPage{}, err
			}
		}
		if !allRemoteSearchFoldersReady(cursor.Folders) {
			break
		}
	}

	if allRemoteSearchFoldersDone(cursor.Folders) {
		sortRemoteSearchHits(hits)
		return maildomain.RemoteSearchPage{
			Hits: hits, Count: len(hits), Folders: len(work.contacted), CandidateUIDs: work.candidateUIDs,
			FoldersSearched: cursor.FolderCount, FoldersTotal: cursor.FolderCount,
		}, nil
	}
	sortRemoteSearchHits(hits)
	return encodeAllFolderRemoteSearchPage(cursor, hits, work)
}

// seedRemoteSearchFolders adds the next batch of folders to the cursor
// inventory, searching them in parallel.
func (commands accountCommands) seedRemoteSearchFolders(
	ctx context.Context,
	state *store.Store,
	accountValue account.Account,
	password []byte,
	criteria transport.RemoteSearchCriteria,
	limit int,
	cursor *maildomain.RemoteSearchCursor,
	work *allFolderRemoteSearchWork,
) error {
	batch := min(remoteSearchParallelFolders, maxRemoteProviderCallsPerInvocation-work.providerCalls)
	if batch <= 0 {
		return nil
	}
	values, more, _, err := state.Folders().ListSelectablePage(ctx, accountValue.ID, batch, cursor.FolderAfterID)
	if err != nil {
		return cli.WrapAppError(cli.ErrorInternal, "cannot page selectable folders for remote search", false, err)
	}
	if len(values) == 0 {
		return cli.NewAppError(cli.ErrorInternal, "selectable folder traversal ended before the remote cursor inventory was complete", false)
	}
	states := make([]maildomain.RemoteSearchFolderCursor, len(values))
	for index, folderValue := range values {
		states[index] = maildomain.RemoteSearchFolderCursor{FolderID: folderValue.ID}
	}
	if err := commands.searchRemoteFoldersParallel(ctx, accountValue, password, criteria, limit, values, states, work); err != nil {
		return err
	}
	cursor.Folders = append(cursor.Folders, states...)
	cursor.FolderAfterID = values[len(values)-1].ID
	if !more {
		if len(cursor.Folders) != cursor.FolderCount {
			return cli.NewAppError(cli.ErrorInternal, "selectable folder count changed during bounded remote-search inventory traversal", false)
		}
		cursor.InventoryComplete = true
		cursor.FolderAfterID = ""
	}
	return nil
}

// fillMissingRemoteSearchHeads refills every folder that has no merge head
// yet, in parallel, as far as the time budget allows.
func (commands accountCommands) fillMissingRemoteSearchHeads(
	ctx context.Context,
	state *store.Store,
	accountValue account.Account,
	password []byte,
	criteria transport.RemoteSearchCriteria,
	limit int,
	cursor *maildomain.RemoteSearchCursor,
	work *allFolderRemoteSearchWork,
) error {
	pending := make([]int, 0)
	for index := range cursor.Folders {
		if !cursor.Folders[index].Done && cursor.Folders[index].Head == nil {
			pending = append(pending, index)
		}
	}
	for len(pending) > 0 && remoteSearchHasBudget(ctx, work) {
		batch := pending[:min(len(pending), remoteSearchParallelFolders, maxRemoteProviderCallsPerInvocation-work.providerCalls)]
		pending = pending[len(batch):]
		values := make([]folder.Folder, len(batch))
		states := make([]maildomain.RemoteSearchFolderCursor, len(batch))
		for position, index := range batch {
			folderValue, err := resolveRemoteCursorFolder(ctx, state, accountValue.ID, cursor.Folders[index])
			if err != nil {
				return err
			}
			folderValue.UIDValidity = cursor.Folders[index].UIDValidity
			values[position] = folderValue
			states[position] = cursor.Folders[index]
		}
		if err := commands.searchRemoteFoldersParallel(ctx, accountValue, password, criteria, limit, values, states, work); err != nil {
			return err
		}
		for position, index := range batch {
			cursor.Folders[index] = states[position]
			if !states[position].Done && states[position].Head == nil {
				pending = append(pending, index)
			}
		}
	}
	return nil
}

// searchRemoteFoldersParallel runs one bounded provider search per folder
// concurrently and then applies the results in folder order.
func (commands accountCommands) searchRemoteFoldersParallel(
	ctx context.Context,
	accountValue account.Account,
	password []byte,
	criteria transport.RemoteSearchCriteria,
	limit int,
	values []folder.Folder,
	states []maildomain.RemoteSearchFolderCursor,
	work *allFolderRemoteSearchWork,
) error {
	pages := make([]transport.RemoteSearchPage, len(values))
	errs := make([]error, len(values))
	var wait sync.WaitGroup
	for index := range values {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			folderValue := values[index]
			if states[index].UIDValidity != 0 {
				folderValue.UIDValidity = states[index].UIDValidity
			}
			pages[index], errs[index] = commands.searchRemoteFolder(ctx, accountValue, password, folderValue, criteria, limit, states[index].NextUID, states[index].PendingUIDs)
		}(index)
	}
	wait.Wait()
	for index := range values {
		if errs[index] != nil {
			return errs[index]
		}
		if err := applyRemoteSearchFolderPage(values[index].ID, criteria, pages[index], &states[index], work); err != nil {
			return err
		}
	}
	return nil
}

// applyRemoteSearchFolderPage records one folder search: the newest match
// becomes the merge head, later matches queue in memory and are also kept in
// the cursor's pending UIDs so a later invocation can resume without loss.
func applyRemoteSearchFolderPage(folderID string, criteria transport.RemoteSearchCriteria, page transport.RemoteSearchPage, state *maildomain.RemoteSearchFolderCursor, work *allFolderRemoteSearchWork) error {
	work.searchCalls++
	work.providerCalls++
	work.candidateUIDs += page.CandidateUIDs
	work.contacted[folderID] = struct{}{}
	if page.UIDValidity == 0 || (state.UIDValidity != 0 && page.UIDValidity != state.UIDValidity) {
		return cli.WrapAppError(cli.ErrorConflict, "remote search cursor is stale because a folder mailbox identity changed", false, maildomain.ErrStaleRemoteSearchCursor)
	}
	hasContinuation := page.NextUID != 0 || len(page.PendingUIDs) != 0
	if (page.MoreAvailable || page.Partial) != hasContinuation {
		return cli.NewAppError(cli.ErrorInternal, "remote-search folder scan returned an inconsistent continuation frontier", false)
	}
	for _, summary := range page.Messages {
		if !remoteDateMatches(summary.InternalDate, criteria.After, criteria.Before) {
			return cli.NewAppError(cli.ErrorInternal, "remote-search folder scan returned a merge head outside the exact date filter", false)
		}
	}
	state.UIDValidity = page.UIDValidity
	state.NextUID = page.NextUID
	state.Head = nil
	state.Done = false
	delete(work.queued, folderID)
	if len(page.Messages) == 0 {
		state.PendingUIDs = append(state.PendingUIDs[:0], page.PendingUIDs...)
		state.Done = !hasContinuation
		return nil
	}
	queued := append([]transport.RemoteMessageSummary(nil), page.Messages[1:]...)
	pending := make([]uint32, 0, len(queued)+len(page.PendingUIDs))
	for _, summary := range queued {
		pending = append(pending, summary.UID)
	}
	state.PendingUIDs = append(pending, page.PendingUIDs...)
	if len(queued) > 0 {
		work.queued[folderID] = queued
	}
	head := page.Messages[0]
	state.Head = &maildomain.RemoteSearchCursorHead{UID: head.UID, InternalDate: head.InternalDate.UTC()}
	work.summaries[remoteSearchHeadKey{folderID: folderID, uid: head.UID}] = head
	return nil
}

// promoteQueuedRemoteSearchHead makes the next in-memory match the folder's
// merge head without a provider call.
func promoteQueuedRemoteSearchHead(state *maildomain.RemoteSearchFolderCursor, work *allFolderRemoteSearchWork) bool {
	queued := work.queued[state.FolderID]
	if len(queued) == 0 || len(state.PendingUIDs) == 0 || state.PendingUIDs[0] != queued[0].UID {
		return false
	}
	next := queued[0]
	work.queued[state.FolderID] = queued[1:]
	state.PendingUIDs = state.PendingUIDs[1:]
	state.Head = &maildomain.RemoteSearchCursorHead{UID: next.UID, InternalDate: next.InternalDate.UTC()}
	work.summaries[remoteSearchHeadKey{folderID: state.FolderID, uid: next.UID}] = next
	return true
}

func allRemoteSearchFoldersReady(states []maildomain.RemoteSearchFolderCursor) bool {
	for _, state := range states {
		if !state.Done && state.Head == nil {
			return false
		}
	}
	return true
}

func allRemoteSearchFoldersDone(states []maildomain.RemoteSearchFolderCursor) bool {
	for _, state := range states {
		if !state.Done {
			return false
		}
	}
	return true
}

func newestRemoteSearchHeadIndex(states []maildomain.RemoteSearchFolderCursor) int {
	selected := -1
	for index := range states {
		head := states[index].Head
		if head == nil {
			continue
		}
		if selected < 0 {
			selected = index
			continue
		}
		current := states[selected].Head
		if head.InternalDate.After(current.InternalDate) ||
			(head.InternalDate.Equal(current.InternalDate) && states[index].FolderID < states[selected].FolderID) ||
			(head.InternalDate.Equal(current.InternalDate) && states[index].FolderID == states[selected].FolderID && head.UID > current.UID) {
			selected = index
		}
	}
	return selected
}

// encodeAllFolderRemoteSearchPage returns a non-terminal page. Any page with a
// next cursor reports more=true; partial=true additionally means some folders
// have not been searched (or refilled) yet, so results so far may not be the
// newest across every folder.
func encodeAllFolderRemoteSearchPage(cursor maildomain.RemoteSearchCursor, hits []maildomain.RemoteSearchHit, work *allFolderRemoteSearchWork) (maildomain.RemoteSearchPage, error) {
	if hits == nil {
		hits = []maildomain.RemoteSearchHit{}
	}
	encoded, err := maildomain.EncodeRemoteSearchCursor(cursor)
	if err != nil {
		return maildomain.RemoteSearchPage{}, cli.WrapAppError(cli.ErrorInternal, "cannot encode the all-folder remote search continuation", false, err)
	}
	searched := 0
	for _, state := range cursor.Folders {
		if state.UIDValidity != 0 {
			searched++
		}
	}
	return maildomain.RemoteSearchPage{
		Hits: hits, Count: len(hits), More: true,
		Partial:    !cursor.InventoryComplete || !allRemoteSearchFoldersReady(cursor.Folders),
		NextCursor: encoded, Folders: len(work.contacted), CandidateUIDs: work.candidateUIDs,
		FoldersSearched: searched, FoldersTotal: cursor.FolderCount,
	}, nil
}
