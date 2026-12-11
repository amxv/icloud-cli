package mail

import (
	"slices"
	"testing"
)

func TestExtractVerificationFindsCodeNearKeyword(t *testing.T) {
	cases := []struct {
		subject, body, code string
	}{
		{"Your sign-in code", "Hi, your verification code is 482913. It expires in 10 minutes. Call 555-0100 for help.", "482913"},
		{"482913 is your Acme code", "Thanks for signing up in 2026.", "482913"},
		{"Login", "Use code ABC-12D to log in.", "ABC-12D"},
		{"Security alert", "Enter this one-time passcode: 739 104", "739104"},
		{"Receipt", "Order 2026 total 1234.", ""},
		{"Welcome", "Visit https://example.test/u/123456/verify?id=99887766 to continue.", ""},
	}
	for _, test := range cases {
		got := ExtractVerification(test.subject, test.body)
		if got.Code != test.code {
			t.Errorf("subject=%q body=%q code=%q want %q", test.subject, test.body, got.Code, test.code)
		}
	}
}

func TestExtractVerificationPrefersVerifyLinkOverChrome(t *testing.T) {
	body := "Open this link to verify your email: https://console.example.test/verify#token=abc123.\n" +
		"Unsubscribe: https://mail.example.test/unsubscribe?u=1\nPrivacy https://example.test/privacy\n" +
		"https://cdn.example.test/logo.png"
	got := ExtractVerification("Verify your email", body)
	if got.Link != "https://console.example.test/verify#token=abc123" {
		t.Fatalf("link = %q", got.Link)
	}
	if !slices.Contains(got.Links, "https://mail.example.test/unsubscribe?u=1") || len(got.Links) != 4 {
		t.Fatalf("links = %v", got.Links)
	}
	if got.Code != "" {
		t.Fatalf("code = %q", got.Code)
	}
}

func TestExtractLinksDedupesAndTrimsPunctuation(t *testing.T) {
	got := ExtractLinks("See (https://a.test/x), https://a.test/x. and <https://b.test/y>", 0)
	if !slices.Equal(got, []string{"https://a.test/x", "https://b.test/y"}) {
		t.Fatalf("links = %v", got)
	}
}
