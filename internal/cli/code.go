package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/amxv/icloud-cli/internal/account"
	maildomain "github.com/amxv/icloud-cli/internal/mail"
	"github.com/spf13/cobra"
)

type mailCodeService interface {
	MailCode(context.Context, string, string, maildomain.MailCodeRequest) (account.Account, maildomain.MailCodeResult, int64, error)
}

type mailCodeData struct {
	AccountID     string                    `json:"account_id"`
	Result        maildomain.MailCodeResult `json:"result"`
	WaitedMS      int64                     `json:"waited_ms"`
	SchemaVersion int64                     `json:"schema_version"`
}

func newMailCodeCommand(state *executionState) *cobra.Command {
	var sender, subject string
	var since, wait time.Duration
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "code",
		Short: "Print the newest sign-in code or verification link from Inbox or Junk",
		Long: "Search Inbox and Junk directly on iCloud (no sync needed) for the newest message since --since that\n" +
			"contains a sign-in code or verification link, and print just that. With --wait, keep checking until one\n" +
			"arrives. Junk is always included because verification mail often lands there.",
		Args: cobra.NoArgs,
		Example: "  icloud mail code\n" +
			"  icloud mail code --from example.com --wait 2m\n" +
			"  icloud mail code --from github.com --since 5m --json",
		Annotations: map[string]string{longRunningAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := ValidateOutputOptions(OutputOptions{JSON: jsonOutput}, OutputSupport{JSON: true}); err != nil {
				return err
			}
			if since <= 0 {
				return NewAppError(ErrorUsage, "--since must be greater than zero", false)
			}
			if wait < 0 || wait > time.Hour {
				return NewAppError(ErrorUsage, "--wait must be between 0s and 1h", false)
			}
			service, ok := state.mail.(mailCodeService)
			if !ok {
				return NewAppError(ErrorConfiguration, "mail code lookup is unavailable", false)
			}
			// --timeout bounds the work after the wait, not the wait itself.
			ctx, cancel := context.WithTimeout(cmd.Context(), wait+state.global.Timeout)
			defer cancel()
			started := time.Now()
			accountValue, result, schemaVersion, err := service.MailCode(ctx, state.global.Home, state.global.Account, maildomain.MailCodeRequest{
				Sender: sender, Subject: subject, Since: started.Add(-since), Wait: wait,
			})
			if err != nil {
				return err
			}
			waited := time.Since(started).Milliseconds()
			if jsonOutput {
				return WriteJSON(state.stdout, OutputEnvelope{OK: true, Data: mailCodeData{
					AccountID: accountValue.ID, Result: result, WaitedMS: waited, SchemaVersion: schemaVersion,
				}, Meta: EnvelopeMeta{RequestID: state.requestID}})
			}
			fields := []CompactField{Field("code", result.Code), Field("link", result.Link)}
			fields = append(fields,
				Field("from", formatAddress(result.From)),
				Field("subject", result.Subject),
				Field("at", result.ReceivedAt),
				Field("folder", result.FolderName),
				Field("message", result.MessageID),
			)
			if strings.TrimSpace(result.MessageID) == "" {
				fields = append(fields, Field("reference", result.Reference))
			}
			fields = append(fields, Field("elapsed", fmt.Sprintf("%.1fs", float64(waited)/1000)))
			return NewCompactTextRenderer(state.stdout).Record("verification", "", fields...)
		},
	}
	command.Flags().StringVar(&sender, "from", "", "Only messages whose From or Reply-To contains this text")
	command.Flags().StringVar(&subject, "subject", "", "Only messages whose subject contains this text")
	command.Flags().DurationVar(&since, "since", 15*time.Minute, "How far back to look, for example 10m or 1h")
	command.Flags().DurationVar(&wait, "wait", 0, "Keep checking for up to this long when nothing matches yet, for example 2m")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit one stable JSON success envelope")
	return command
}
