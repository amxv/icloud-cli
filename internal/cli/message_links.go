package cli

import (
	"bytes"
	"context"
	"errors"

	maildomain "github.com/amxv/icloud-cli/internal/mail"
)

const (
	maxShownLinks       = 10
	maxLinkScanBodySize = 1 << 20
)

var errLinkScanLimit = errors.New("link scan limit reached")

type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (buffer *cappedBuffer) Write(value []byte) (int, error) {
	room := buffer.limit - buffer.Len()
	if room <= 0 {
		return 0, errLinkScanLimit
	}
	if len(value) > room {
		buffer.Buffer.Write(value[:room])
		return room, errLinkScanLimit
	}
	return buffer.Buffer.Write(value)
}

// messageBodyLinks lists the distinct links in a message's text body, then
// its HTML body (for links that exist only as anchors). A body that cannot be
// read simply contributes no links.
func messageBodyLinks(ctx context.Context, source maildomain.ContentSource, limit int) []string {
	if source == nil {
		return nil
	}
	seen := map[string]struct{}{}
	links := []string{}
	for _, format := range []maildomain.ContentFormat{maildomain.ContentText, maildomain.ContentHTML} {
		buffer := &cappedBuffer{limit: maxLinkScanBodySize}
		_ = source.WriteBody(ctx, format, buffer)
		for _, link := range maildomain.ExtractLinks(buffer.String(), 0) {
			if _, ok := seen[link]; ok {
				continue
			}
			seen[link] = struct{}{}
			links = append(links, link)
			if len(links) == limit {
				return links
			}
		}
	}
	return links
}
