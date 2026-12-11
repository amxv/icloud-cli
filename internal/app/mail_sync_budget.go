package app

import (
	"context"
	"errors"
	"time"

	"github.com/amxv/icloud-cli/internal/account"
	"github.com/amxv/icloud-cli/internal/cli"
	"github.com/amxv/icloud-cli/internal/config"
	"github.com/amxv/icloud-cli/internal/folder"
	maildomain "github.com/amxv/icloud-cli/internal/mail"
	"github.com/amxv/icloud-cli/internal/store"
	"github.com/amxv/icloud-cli/internal/transport"
)

const (
	// syncMaxPagesPerFolder bounds one folder's work in a plain mail sync
	// when the command has no deadline.
	syncMaxPagesPerFolder = 50
	// syncPageMargin is kept in reserve after the slowest page so far before
	// another page is started.
	syncPageMargin = 2 * time.Second
)

// syncFolderWithinBudget syncs one folder page by page until it is current,
// committing each page as it finishes. It stops early, keeping what was
// committed, when the command's deadline would not leave room for another
// page or a later page times out.
func (commands accountCommands) syncFolderWithinBudget(
	ctx context.Context,
	state *store.Store,
	paths config.AppPaths,
	accountValue account.Account,
	password []byte,
	folderValue folder.Folder,
	limit int,
) (maildomain.SyncSummary, string, error) {
	var total maildomain.SyncSummary
	var usedUsername string
	var slowest time.Duration
	for page := 0; ; page++ {
		if page > 0 {
			if page >= syncMaxPagesPerFolder {
				total.StopReason = maildomain.DrainStopMaxPages
				return total, usedUsername, nil
			}
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < slowest+syncPageMargin {
				total.StopReason = maildomain.DrainStopDeadline
				return total, usedUsername, nil
			}
		}
		started := time.Now()
		summary, username, err := commands.syncMailbox(ctx, state, paths, accountValue, password, folderValue, limit)
		if username != "" {
			usedUsername = username
			accountValue.IMAPUsername = username
		}
		if summary.FolderID != "" {
			total = foldSyncSummary(total, summary)
		}
		if err != nil {
			if page > 0 && syncDeadlineError(ctx, err) {
				total.MoreAvailable = true
				total.StopReason = maildomain.DrainStopDeadline
				return total, usedUsername, nil
			}
			return total, usedUsername, err
		}
		slowest = max(slowest, time.Since(started))
		if !summary.MoreAvailable {
			return total, usedUsername, nil
		}
	}
}

func foldSyncSummary(total, page maildomain.SyncSummary) maildomain.SyncSummary {
	if total.Pages == 0 {
		page.Pages = 1
		page.ChangedMessageIDs = append([]string(nil), page.ChangedMessageIDs...)
		return page
	}
	total.Fetched += page.Fetched
	total.Created += page.Created
	total.Updated += page.Updated
	total.Reconciled += page.Reconciled
	total.StateChanges += page.StateChanges
	total.IdentityMerges += page.IdentityMerges
	total.DedupeConflicts += page.DedupeConflicts
	total.LastUID = page.LastUID
	total.MoreAvailable = page.MoreAvailable
	total.CompletedAt = page.CompletedAt
	total.Checkpoint = page.Checkpoint
	if page.OutboundReconcile != nil {
		total.OutboundReconcile = page.OutboundReconcile
	}
	total.ChangedMessageIDs = append(total.ChangedMessageIDs, page.ChangedMessageIDs...)
	total.Pages++
	return total
}

func syncDeadlineError(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var appErr *cli.AppError
	if errors.As(err, &appErr) {
		if stage, ok := appErr.Details["stage"]; ok && stage == transport.StageTimeout {
			return true
		}
	}
	return false
}
