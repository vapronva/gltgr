package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	tgMaxMessageChars      = 4096
	tgTruncateMarker       = "\n…<i>(truncated)</i>"
	tgTruncateSuffixBudget = 32
	tgResponseMaxBytes     = 64 << 10
	shortSHALen            = 8
)

func (s *Server) scrubTG(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), s.cfg.TelegramToken, "<redacted>"))
}

func (s *Server) sendTelegram(ctx context.Context, text string) error {
	form := url.Values{
		"chat_id":                  {s.cfg.TelegramChatID},
		"text":                     {truncateTelegramHTML(text)},
		"parse_mode":               {"HTML"},
		"disable_web_page_preview": {"true"},
	}
	if s.cfg.TelegramThreadID != 0 {
		form.Set("message_thread_id", strconv.FormatInt(s.cfg.TelegramThreadID, 10))
	}
	u := fmt.Sprintf("%s/bot%s/sendMessage", s.cfg.TelegramBaseURL, s.cfg.TelegramToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return s.scrubTG(fmt.Errorf("telegram request: %w", err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return s.scrubTG(fmt.Errorf("telegram request: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, tgResponseMaxBytes))
	if resp.StatusCode != http.StatusOK {
		return s.scrubTG(fmt.Errorf("telegram %d: %s", resp.StatusCode, bytes.TrimSpace(rb)))
	}
	return nil
}

func escapeLine(s string) string {
	return html.EscapeString(strings.Join(strings.Fields(s), " "))
}

func telegramLink(href, label string) string {
	return fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(href), escapeLine(label))
}

func repoLink(p Project) string {
	return telegramLink(p.WebURL, p.PathWithNamespace)
}

func refLink(p Project, kind, name string) string {
	if kind == "tag" {
		return telegramLink(p.WebURL+"/-/tags/"+url.PathEscape(name), name)
	}
	return telegramLink(p.WebURL+"/-/tree/"+url.PathEscape(name), name)
}

func formatMessage(
	ev *PushEvent,
	refKind, refName string,
	stats diffStats,
	summary string,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<b>[%s:%s]</b> %d new %s by %s",
		repoLink(ev.Project), refLink(ev.Project, refKind, refName),
		ev.TotalCommitsCount, plural(ev.TotalCommitsCount, "commit"),
		escapeLine(ev.UserName))
	if ev.UserUsername != "" {
		fmt.Fprintf(&b, " (<code>%s</code>)", escapeLine(ev.UserUsername))
	}
	b.WriteString("\n")
	if isZeroSHA(ev.Before) {
		fmt.Fprintf(&b, "// new %s\n", refKind)
	}
	for _, c := range ev.Commits {
		fmt.Fprintf(&b, "\n[%s] %s",
			telegramLink(c.URL, shortSHA(c.ID)), escapeLine(commitTitle(c.Message, c.Title)))
	}
	if ev.TotalCommitsCount > len(ev.Commits) {
		fmt.Fprintf(&b, "\n\n<i>… and %d more (gitlab caps payload at 20)</i>",
			ev.TotalCommitsCount-len(ev.Commits))
	}
	b.WriteString(diffLine(ev, refName, stats))
	if summary != "" {
		fmt.Fprintf(&b, "\n// <i>%s</i>", escapeLine(summary))
	}
	return b.String()
}

func diffLine(ev *PushEvent, refName string, stats diffStats) string {
	label := "full diff"
	if compareFrom(ev, refName) == "" {
		label = "latest commit"
	}
	link := telegramLink(fullDiffURL(ev, refName), label)
	if stats.unavailable {
		return "\n\n// diff stats unavailable, " + link
	}
	if stats.files == 0 {
		return ""
	}
	totals := fmt.Sprintf("+%d/−%d across %d %s",
		stats.additions, stats.deletions, stats.files, plural(stats.files, "file"))
	if stats.partial {
		totals = "partial totals " + totals
	}
	return "\n\n// " + totals + ", " + link
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func shortSHA(id string) string {
	if len(id) > shortSHALen {
		return id[:shortSHALen]
	}
	return id
}

func commitTitle(message, title string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	if first = strings.TrimSpace(first); first != "" {
		return first
	}
	return strings.TrimSpace(title)
}

func visibleUTF16Len(s string) int {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	n := 0
	for _, r := range html.UnescapeString(b.String()) {
		n += utf16.RuneLen(r)
	}
	return n
}

func truncateTelegramHTML(text string) string {
	if visibleUTF16Len(text) <= tgMaxMessageChars {
		return text
	}
	budget := tgMaxMessageChars - tgTruncateSuffixBudget
	var b strings.Builder
	used := 0
	for line := range strings.SplitSeq(text, "\n") {
		w := visibleUTF16Len(line)
		if used+w > budget {
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		used += w + 1
	}
	return b.String() + tgTruncateMarker
}
