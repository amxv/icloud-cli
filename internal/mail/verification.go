package mail

import (
	"regexp"
	"strings"
	"unicode"
)

// VerificationMatch is the sign-in code and/or link found in a message.
type VerificationMatch struct {
	Code  string   `json:"code,omitempty"`
	Link  string   `json:"link,omitempty"`
	Links []string `json:"links,omitempty"`
}

func (match VerificationMatch) Found() bool { return match.Code != "" || match.Link != "" }

var (
	linkPattern        = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'\x60]+`)
	numericCodePattern = regexp.MustCompile(`(?:^|[^\w./#=&?-])(\d{4,8}|\d{3}[- ]\d{3})(?:$|[^\w/#=&?-])`)
	alnumCodePattern   = regexp.MustCompile(`(?:^|[^\w./#=&?-])([A-Z0-9]{3,5}-[A-Z0-9]{3,5}|[A-Z0-9]{6,8})(?:$|[^\w/#=&?-])`)
	codeKeywords       = []string{"code", "passcode", "otp", "one-time", "one time", "verification", "verify", "security", "pin", "sign in", "sign-in", "login", "log in", "confirm", "token"}
	linkGoodWords      = []string{"verify", "verification", "confirm", "magic", "login", "log-in", "signin", "sign-in", "sign_in", "auth", "token", "activate", "validate", "callback", "otp", "session", "invite", "reset"}
	linkBadWords       = []string{"unsubscribe", "privacy", "terms", "legal", "help", "support", "preferences", "settings", "facebook.com", "twitter.com", "x.com/", "linkedin.com", "instagram.com", "youtube.com", "apple.com/legal"}
)

// ExtractLinks returns the distinct http(s) links in text, in order, with
// trailing punctuation trimmed. At most limit links are returned.
func ExtractLinks(text string, limit int) []string {
	seen := map[string]struct{}{}
	links := []string{}
	for _, raw := range linkPattern.FindAllString(text, -1) {
		link := trimLink(raw)
		if len(link) < len("http://x.y") {
			continue
		}
		if _, ok := seen[link]; ok {
			continue
		}
		seen[link] = struct{}{}
		links = append(links, link)
		if limit > 0 && len(links) == limit {
			break
		}
	}
	return links
}

func trimLink(value string) string {
	value = strings.TrimRightFunc(value, func(r rune) bool {
		return strings.ContainsRune(".,;:!?)]}>*'\"", r)
	})
	// Keep a closing parenthesis that balances one inside the URL.
	return value
}

// ExtractVerification finds the most likely sign-in code and verification
// link in a message's subject and body text.
func ExtractVerification(subject, body string) VerificationMatch {
	match := VerificationMatch{}
	if code := bestCode(subject, true); code != "" {
		match.Code = code
	} else {
		match.Code = bestCode(body, false)
	}
	links := ExtractLinks(body, 0)
	match.Link = bestLink(links, body)
	if len(links) > 10 {
		links = links[:10]
	}
	match.Links = links
	return match
}

func bestCode(text string, subject bool) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	// Links carry long digit runs (IDs, timestamps) that are never the code.
	stripped := linkPattern.ReplaceAllStringFunc(text, func(link string) string { return strings.Repeat(" ", len(link)) })
	lower := strings.ToLower(stripped)
	best, bestScore := "", 0
	consider := func(candidate string, start int, numeric bool) {
		score := 0
		digits := 0
		for _, r := range candidate {
			if unicode.IsDigit(r) {
				digits++
			}
		}
		if !numeric && (digits == 0 || digits == len(candidate)) {
			return
		}
		if numeric && len(candidate) == 4 && (strings.HasPrefix(candidate, "19") || strings.HasPrefix(candidate, "20")) {
			score -= 2
		}
		if digits == 6 || len(candidate) == 6 {
			score += 2
		}
		if distance := keywordDistance(lower, start, len(candidate)); distance >= 0 {
			switch {
			case distance <= 40:
				score += 4
			case distance <= 120:
				score += 2
			}
		}
		if subject {
			score++
		}
		if score > bestScore {
			best, bestScore = candidate, score
		}
	}
	for _, found := range numericCodePattern.FindAllStringSubmatchIndex(stripped, -1) {
		consider(stripped[found[2]:found[3]], found[2], true)
	}
	for _, found := range alnumCodePattern.FindAllStringSubmatchIndex(stripped, -1) {
		consider(stripped[found[2]:found[3]], found[2], false)
	}
	// Require keyword context (or a short subject) so a phone number or an
	// order total is not reported as a code.
	if bestScore < 4 {
		return ""
	}
	return strings.ReplaceAll(best, " ", "")
}

func keywordDistance(lower string, start, length int) int {
	best := -1
	for _, keyword := range codeKeywords {
		for offset := 0; ; {
			index := strings.Index(lower[offset:], keyword)
			if index < 0 {
				break
			}
			index += offset
			distance := start - (index + len(keyword))
			if index > start {
				distance = index - (start + length)
			}
			if distance < 0 {
				distance = 0
			}
			if best < 0 || distance < best {
				best = distance
			}
			offset = index + len(keyword)
		}
	}
	return best
}

func bestLink(links []string, body string) string {
	lowerBody := strings.ToLower(body)
	best, bestScore := "", 0
	for _, link := range links {
		lower := strings.ToLower(link)
		score := 0
		for _, word := range linkGoodWords {
			if strings.Contains(lower, word) {
				score += 3
			}
		}
		for _, word := range linkBadWords {
			if strings.Contains(lower, word) {
				score -= 6
			}
		}
		if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".gif") || strings.HasSuffix(lower, ".jpg") {
			score -= 6
		}
		if index := strings.Index(lowerBody, lower); index >= 0 {
			context := lowerBody[max(0, index-120):index]
			for _, word := range []string{"verify", "confirm", "sign in", "log in", "click", "open this link", "magic link", "activate"} {
				if strings.Contains(context, word) {
					score += 2
				}
			}
		}
		if score > bestScore {
			best, bestScore = link, score
		}
	}
	return best
}
