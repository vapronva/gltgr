package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const tgMaxMessageChars = 4096

func (s *Server) sendTelegram(ctx context.Context, text string) error {
	form := url.Values{
		"chat_id":                  {s.cfg.TelegramChatID},
		"text":                     {text},
		"parse_mode":               {"HTML"},
		"disable_web_page_preview": {"true"},
	}
	if s.cfg.TelegramThreadID != 0 {
		form.Set("message_thread_id", strconv.FormatInt(s.cfg.TelegramThreadID, 10))
	}
	endpoint := s.cfg.TelegramBaseURL + "/bot" + s.cfg.TelegramToken + "/sendMessage"
	headers := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	var result struct {
		OK bool
	}
	if _, err := s.request(ctx, endpoint, headers, strings.NewReader(form.Encode()), defaultHTTPTimeout, &result); err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), s.cfg.TelegramToken, "<redacted>"))
	}
	if !result.OK {
		return errors.New("telegram rejected message")
	}
	return nil
}

func escapeLine(s string) string {
	return html.EscapeString(strings.Join(strings.Fields(s), " "))
}

func telegramLink(href, label string) string {
	return `<a href="` + html.EscapeString(href) + `">` + escapeLine(label) + "</a>"
}

func repoLink(p Project) string {
	return telegramLink(p.WebURL, p.PathWithNamespace)
}

func refLink(p Project, kind, name string) string {
	route := "/-/tree/"
	if kind == "tag" {
		route = "/-/tags/"
	}
	return telegramLink(p.WebURL+route+url.PathEscape(name), name)
}

type notification struct {
	parts    []string
	text     strings.Builder
	chars    int
	entities int
}

func (n *notification) flush() {
	n.parts = append(n.parts, n.text.String())
	n.text.Reset()
	n.chars, n.entities = 0, 0
}

func visibleLength(markup string) int {
	chars := 0
	for markup != "" {
		raw, tag, _ := strings.Cut(markup, "<")
		chars += utf8.RuneCountInString(html.UnescapeString(raw))
		_, markup, _ = strings.Cut(tag, ">")
	}
	return chars
}

func (n *notification) line(prefix, text, suffix string) {
	text = strings.Join(strings.Fields(text), " ")
	for {
		width := visibleLength(prefix)
		room := tgMaxMessageChars - n.chars - width
		end := len(text)
		if room >= 0 {
			for i := range text {
				if room == 0 {
					end = i
					break
				}
				room--
			}
		}
		line := prefix + html.EscapeString(text[:end]) + suffix
		entities := strings.Count(line, "</")
		fitsAlone := n.chars > 0 && end < len(text) && width+utf8.RuneCountInString(text) <= tgMaxMessageChars
		if n.chars > 0 && (room < 0 || end == 0 && text != "" || fitsAlone || n.text.Len()+len(line) > 32768 || n.entities+entities > 100) {
			n.flush()
			prefix = strings.TrimLeft(prefix, "\n")
			continue
		}
		n.text.WriteString(line)
		n.chars = tgMaxMessageChars - room
		n.entities += entities
		if end == len(text) {
			return
		}
		n.flush()
		text, prefix = text[end:], ""
		if suffix != "" {
			prefix = "<i>"
		}
	}
}

func (p push) messages(stats diffStats, summary string) []string {
	ev := p.PushEvent
	var b strings.Builder
	fmt.Fprintf(&b, "<b>[%s:%s]</b> %d new %s by %s",
		repoLink(ev.Project), refLink(ev.Project, p.kind, p.name),
		ev.TotalCommitsCount, plural(ev.TotalCommitsCount, "commit"), escapeLine(ev.UserName))
	if ev.UserUsername != "" {
		fmt.Fprintf(&b, " (<code>%s</code>)", escapeLine(ev.UserUsername))
	}
	b.WriteByte('\n')
	if isZeroSHA(ev.Before) {
		fmt.Fprintf(&b, "// new %s\n", p.kind)
	}
	var message notification
	message.line(b.String(), "", "")
	for _, c := range ev.Commits {
		message.line("\n["+telegramLink(c.URL, shortSHA(c.ID))+"] ", c.title(), "")
	}
	if n := ev.TotalCommitsCount - len(ev.Commits); n > 0 {
		message.line(fmt.Sprintf("\n\n<i>… and %d more</i>", n), "", "")
	}
	message.line(diffLine(p.link, stats), "", "")
	if summary != "" {
		message.line("\n// <i>", summary, "</i>")
	}
	message.flush()
	return message.parts
}

func diffLine(link string, stats diffStats) string {
	if stats.Files == 0 && !stats.unavailable {
		return ""
	}
	if stats.unavailable {
		return "\n\n// diff stats unavailable, " + link
	}
	totals := fmt.Sprintf("+%d/−%d across %d %s", stats.Additions, stats.Deletions, stats.Files, plural(stats.Files, "file"))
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
	return id[:min(8, len(id))]
}
