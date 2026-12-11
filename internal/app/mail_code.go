package app

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amxv/icloud-cli/internal/account"
	"github.com/amxv/icloud-cli/internal/cli"
	"github.com/amxv/icloud-cli/internal/folder"
	maildomain "github.com/amxv/icloud-cli/internal/mail"
	"github.com/amxv/icloud-cli/internal/secret"
	"github.com/amxv/icloud-cli/internal/store"
	"github.com/amxv/icloud-cli/internal/transport"
)

const (
	mailCodeCandidatesPerFolder = 5
	mailCodeBodyChecks          = 3
	mailCodeBodyScanBytes       = 1 << 20
)

type mailCodeCandidate struct {
	folder  folder.Folder
	hit     maildomain.RemoteSearchHit
	summary transport.RemoteMessageSummary
}

func (commands accountCommands) MailCode(ctx context.Context, home, accountSelector string, request maildomain.MailCodeRequest) (account.Account, maildomain.MailCodeResult, int64, error) {
	state, err := openState(ctx, home)
	if err != nil {
		return account.Account{}, maildomain.MailCodeResult{}, 0, err
	}
	defer state.Close()
	accountValue, err := state.Accounts().ResolveSelected(ctx, accountSelector)
	if err != nil {
		return account.Account{}, maildomain.MailCodeResult{}, state.SchemaVersion(), mapAccountError(err)
	}
	folders := make([]folder.Folder, 0, 2)
	for _, selector := range []string{string(folder.KindInbox), string(folder.KindJunk)} {
		value, resolveErr := resolveMailFolder(ctx, state, accountValue.ID, selector)
		if resolveErr != nil {
			if selector == string(folder.KindInbox) {
				return account.Account{}, maildomain.MailCodeResult{}, state.SchemaVersion(), resolveErr
			}
			continue
		}
		folders = append(folders, value)
	}
	_, credential, err := state.Accounts().Credential(ctx, accountValue.ID)
	if err != nil {
		return account.Account{}, maildomain.MailCodeResult{}, state.SchemaVersion(), mapAccountError(err)
	}
	password, err := secret.NewManager(commands.keyring).Resolve(ctx, credential)
	if err != nil {
		return account.Account{}, maildomain.MailCodeResult{}, state.SchemaVersion(), mapCredentialError(err)
	}
	defer zeroBytes(password)

	since := request.Since.UTC()
	criteria := transport.RemoteSearchCriteria{Sender: strings.TrimSpace(request.Sender), Subject: strings.TrimSpace(request.Subject), After: &since}
	options := maildomain.SearchOptions{Sender: criteria.Sender, Subject: criteria.Subject, After: &since, Limit: mailCodeCandidatesPerFolder}
	deadline := time.Now().Add(request.Wait)
	interval := request.PollInterval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	checkedBodies := map[string]struct{}{}
	checks := 0
	for {
		checks++
		candidates, searchErr := commands.mailCodeCandidates(ctx, state, accountValue, password, folders, criteria, options)
		if searchErr != nil {
			return accountValue, maildomain.MailCodeResult{}, state.SchemaVersion(), searchErr
		}
		for index, candidate := range candidates {
			if match := maildomain.ExtractVerification(candidate.summary.Envelope.Subject, completePreview(candidate.summary.Snippet)); match.Code != "" || match.Link != "" && index == 0 {
				return accountValue, mailCodeResult(candidate, match, "preview", "", checks), state.SchemaVersion(), nil
			}
			if len(checkedBodies) >= mailCodeBodyChecks {
				continue
			}
			if _, done := checkedBodies[candidate.hit.Reference]; done {
				continue
			}
			checkedBodies[candidate.hit.Reference] = struct{}{}
			messageID, body, bodyErr := commands.mailCodeBody(ctx, home, accountSelector, candidate.hit.Reference)
			if bodyErr != nil {
				return accountValue, maildomain.MailCodeResult{}, state.SchemaVersion(), bodyErr
			}
			if match := maildomain.ExtractVerification(candidate.summary.Envelope.Subject, body); match.Found() {
				return accountValue, mailCodeResult(candidate, match, "body", messageID, checks), state.SchemaVersion(), nil
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		timer := time.NewTimer(min(interval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return accountValue, maildomain.MailCodeResult{}, state.SchemaVersion(), cli.WrapAppError(cli.ErrorUnavailable, "stopped waiting for a verification email", true, ctx.Err())
		case <-timer.C:
		}
	}
	message := "no sign-in code or verification link found in Inbox or Junk since " + since.Format(time.RFC3339)
	if request.Wait > 0 {
		message += " after waiting " + request.Wait.String()
	}
	appErr := cli.NewAppError(cli.ErrorNotFound, message, true)
	appErr.Details = map[string]any{"since": since, "checks": checks, "folders": len(folders)}
	return accountValue, maildomain.MailCodeResult{}, state.SchemaVersion(), appErr
}

// mailCodeCandidates searches every folder in parallel and returns matching
// messages newest first.
func (commands accountCommands) mailCodeCandidates(ctx context.Context, state *store.Store, accountValue account.Account, password []byte, folders []folder.Folder, criteria transport.RemoteSearchCriteria, options maildomain.SearchOptions) ([]mailCodeCandidate, error) {
	pages := make([]transport.RemoteSearchPage, len(folders))
	errs := make([]error, len(folders))
	var wait sync.WaitGroup
	for index := range folders {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			pages[index], errs[index] = commands.searchRemoteFolder(ctx, accountValue, password, folders[index], criteria, mailCodeCandidatesPerFolder, 0, nil)
		}(index)
	}
	wait.Wait()
	candidates := make([]mailCodeCandidate, 0)
	for index, page := range pages {
		if errs[index] != nil {
			return nil, errs[index]
		}
		for _, summary := range page.Messages {
			if summary.InternalDate.Before(*criteria.After) {
				continue
			}
			hit, err := commands.remoteSearchHit(ctx, state, accountValue.ID, folders[index], page.UIDValidity, summary, options)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, mailCodeCandidate{folder: folders[index], hit: hit, summary: summary})
		}
	}
	sort.SliceStable(candidates, func(left, right int) bool {
		return candidates[left].summary.InternalDate.After(candidates[right].summary.InternalDate)
	})
	return candidates, nil
}

// mailCodeBody caches one remote message and returns its decoded text.
func (commands accountCommands) mailCodeBody(ctx context.Context, home, accountSelector, reference string) (string, string, error) {
	_, outcomes, _, err := commands.MailHydrate(ctx, home, accountSelector, []string{reference})
	if err != nil {
		return "", "", err
	}
	if len(outcomes) != 1 || outcomes[0].MessageID == "" {
		return "", "", cli.NewAppError(cli.ErrorInternal, "remote message hydration returned no stable local message ID", false)
	}
	messageID := outcomes[0].MessageID
	_, _, source, _, err := commands.MailMessage(ctx, home, accountSelector, messageID)
	if err != nil {
		return messageID, "", err
	}
	var text strings.Builder
	for _, format := range []maildomain.ContentFormat{maildomain.ContentText, maildomain.ContentHTML} {
		var buffer bytes.Buffer
		if err := source.WriteBody(ctx, format, &buffer); err != nil && !errors.Is(err, maildomain.ErrContentUnavailable) {
			continue
		}
		if buffer.Len() > mailCodeBodyScanBytes {
			buffer.Truncate(mailCodeBodyScanBytes)
		}
		text.WriteString(buffer.String())
		text.WriteString("\n")
	}
	return messageID, text.String(), nil
}

// completePreview drops the last word of a truncated preview so a link or
// code cut off mid-way is never reported.
func completePreview(snippet string) string {
	trimmed := strings.TrimSpace(snippet)
	if !strings.HasSuffix(trimmed, "…") {
		return trimmed
	}
	if index := strings.LastIndexAny(trimmed, " \t\n"); index >= 0 {
		return trimmed[:index]
	}
	return ""
}

func mailCodeResult(candidate mailCodeCandidate, match maildomain.VerificationMatch, source, messageID string, checks int) maildomain.MailCodeResult {
	if messageID == "" {
		messageID = candidate.hit.CachedMessageID
	}
	return maildomain.MailCodeResult{
		VerificationMatch: match,
		From:              candidate.hit.From,
		Subject:           candidate.hit.Subject,
		ReceivedAt:        candidate.hit.InternalDate,
		FolderID:          candidate.folder.ID,
		FolderName:        candidate.folder.Name,
		Reference:         candidate.hit.Reference,
		MessageID:         messageID,
		Source:            source,
		Checks:            checks,
	}
}
