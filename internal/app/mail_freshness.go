package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/amxv/icloud-cli/internal/cli"
	"github.com/amxv/icloud-cli/internal/folder"
	maildomain "github.com/amxv/icloud-cli/internal/mail"
	"github.com/amxv/icloud-cli/internal/store"
)

// localSyncFreshness reports when the folders behind a local read last synced.
// With no folder selected it covers every sync-enabled folder.
func localSyncFreshness(ctx context.Context, state *store.Store, accountID string, selected folder.Folder, now time.Time) (*maildomain.SyncFreshness, error) {
	folders := []folder.Folder{}
	if selected.ID != "" {
		folders = append(folders, selected)
	} else {
		cursor := ""
		for {
			values, more, next, err := state.Folders().ListSyncEnabledPage(ctx, accountID, syncFolderSchedulePageSize, cursor)
			if err != nil {
				return nil, cli.WrapAppError(cli.ErrorInternal, "cannot list synchronized folders", false, err)
			}
			folders = append(folders, values...)
			if !more || next == "" || next == cursor {
				break
			}
			cursor = next
		}
	}
	if len(folders) == 0 {
		return nil, nil
	}
	result := &maildomain.SyncFreshness{Folders: make([]maildomain.FolderSyncTime, 0, len(folders))}
	never := false
	for _, value := range folders {
		entry := maildomain.FolderSyncTime{FolderID: value.ID, FolderName: value.Name}
		checkpoint, err := state.Mail().Checkpoint(ctx, accountID, value.ID)
		if err != nil && !errors.Is(err, maildomain.ErrCheckpointNotFound) {
			return nil, cli.WrapAppError(cli.ErrorInternal, "cannot read folder synchronization state", false, err)
		}
		if err == nil && checkpoint.LastSuccessAt != nil {
			at := checkpoint.LastSuccessAt.UTC()
			entry.SyncedAt = &at
			if result.SyncedAt == nil || at.Before(*result.SyncedAt) {
				result.SyncedAt = &at
			}
		} else {
			never = true
		}
		result.Folders = append(result.Folders, entry)
	}
	if never {
		result.SyncedAt = nil
	}
	stale := make([]string, 0, len(result.Folders))
	for _, entry := range result.Folders {
		switch {
		case entry.SyncedAt == nil:
			stale = append(stale, entry.FolderName+" never synced")
		case now.Sub(*entry.SyncedAt) > maildomain.SyncFreshnessThreshold:
			stale = append(stale, fmt.Sprintf("%s synced %s ago", entry.FolderName, humanAge(now.Sub(*entry.SyncedAt))))
		}
	}
	if len(stale) > 0 {
		result.Stale = true
		if len(stale) > 3 {
			stale = append(stale[:3], fmt.Sprintf("%d more", len(stale)-3))
		}
		result.Warning = "local data may be missing recent mail (" + strings.Join(stale, ", ") + "); run icloud mail sync, add --sync, or search with --remote"
	}
	return result, nil
}

func humanAge(age time.Duration) string {
	switch {
	case age >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(age.Hours()/24))
	case age >= 2*time.Hour:
		return fmt.Sprintf("%dh", int(age.Hours()))
	default:
		return fmt.Sprintf("%dm", max(1, int(age.Minutes())))
	}
}
