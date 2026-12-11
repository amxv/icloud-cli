package mail

import "time"

// MailCodeRequest finds the newest sign-in code or verification link that
// arrived in Inbox or Junk since a point in time, optionally waiting for it.
type MailCodeRequest struct {
	Sender       string
	Subject      string
	Since        time.Time
	Wait         time.Duration
	PollInterval time.Duration
}

type MailCodeResult struct {
	VerificationMatch
	From       Address   `json:"from"`
	Subject    string    `json:"subject"`
	ReceivedAt time.Time `json:"received_at"`
	FolderID   string    `json:"folder_id"`
	FolderName string    `json:"folder_name"`
	Reference  string    `json:"reference"`
	MessageID  string    `json:"message_id,omitempty"`
	// Source says where the match was read: the subject and body preview the
	// server search returned, or the full body after caching the message.
	Source string `json:"source"`
	Checks int    `json:"checks"`
}
