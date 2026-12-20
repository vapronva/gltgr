package main

import (
	"encoding/json"
	"html"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
)

type relayAPI func(*http.Request) string

func (api relayAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	body := api(r)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func testRelay(api relayAPI) *Server {
	s := newServer(Config{
		GitlabBaseURL: "https://git.example", TelegramBaseURL: "https://tg.example",
		OpenRouterBaseURL: "https://ai.example", OpenRouterEnabled: true,
		OpenRouterTimeout: 25 * time.Second, AIPersona: aiPersonaSummary,
		DiffMaxLinesAI: 1200, DiffMaxBytesPerFile: 8000,
	}, zerolog.Nop())
	s.client.Transport = api
	return s
}

func TestParallelEnrichment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var payload aiPushPayload
		var message string
		s := testRelay(func(r *http.Request) string {
			switch path.Base(r.URL.Path) {
			case "compare":
				time.Sleep(20 * time.Second)
				return `{"diffs":[{"new_path":"a","diff":"--- a\n+++ b\n@@ -1 +1 @@\n-old\n+new"}]}`
			case "commits":
				time.Sleep(20 * time.Second)
				return `[{"title":"previous","committed_date":"2026-01-01T00:00:00Z"}]`
			case "completions":
				var chat chatReq
				if err := json.NewDecoder(r.Body).Decode(&chat); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(chat.Messages[1].Content), &payload); err != nil {
					t.Fatal(err)
				}
				return `{"choices":[{"message":{"content":"summary"}}]}`
			case "sendMessage":
				message = r.FormValue("text")
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
			return `{"ok":true}`
		})
		start := time.Now()
		if err := s.processPush(t.Context(), &PushEvent{Before: "abc", After: "def"}); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 20*time.Second {
			t.Fatalf("two 20s GitLab reads took %s", elapsed)
		}
		if len(payload.RecentCommits) != 1 || payload.RecentCommits[0].CommittedDate != "2026-01-01 03:00 UTC+3" ||
			payload.Additions != 1 || payload.Deletions != 1 || !strings.Contains(message, "<i>summary</i>") {
			t.Fatalf("payload %+v, message %q", payload, message)
		}
	})
}

func TestDiscardIncompleteDiff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var message string
		s := testRelay(func(r *http.Request) string {
			switch path.Base(r.URL.Path) {
			case "compare":
				<-started
				return `{"diffs":[{"diff":"@@ hunk\n+one"},`
			case "commits":
				close(started)
				<-r.Context().Done()
			case "sendMessage":
				message = r.FormValue("text")
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
			return `{"ok":true}`
		})
		start := time.Now()
		if err := s.processPush(t.Context(), &PushEvent{Before: "a", After: "b"}); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != 0 || !strings.Contains(message, "diff stats unavailable") {
			t.Fatalf("expected immediate fallback, got %q after %s", message, time.Since(start))
		}
	})
}

func TestPagedDiff(t *testing.T) {
	s := testRelay(func(r *http.Request) string {
		switch r.URL.Query().Get("page") {
		case "1":
			return `[{"new_path":"a","diff":"@@ h\n+🐴\n+after\n"},` +
				strings.Repeat(`{"new_path":"b","diff":null},`, commitDiffPerPage-2) +
				`{"new_path":"c","diff":"@@ h\n+more"}]`
		case "2":
			return `[{"old_path":"old","new_path":"end","renamed_file":true,"diff":"@@ h\n-gone"},{"too_large":true}]`
		default:
			t.Errorf("unexpected request %s", r.URL)
			return "[]"
		}
	})
	s.cfg.DiffMaxBytesPerFile = 8
	s.cfg.DiffMaxLinesAI = 3
	diffs, err := s.fetchDiffs(t.Context(), &PushEvent{After: "tip"}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := diffStats{Files: commitDiffPerPage + 2, Additions: 3, Deletions: 1, partial: true}
	if diffs.stats != want || len(diffs.paths) != want.Files || diffs.paths[commitDiffPerPage] != "old → end" {
		t.Fatalf("got %+v and paths %q", diffs.stats, diffs.paths)
	}
	if preview := strings.Join(diffs.preview, ""); !diffs.truncated || preview != "--- a\n@@ h\n+\n… [file truncated]\n--- b\n\n\n… [additional files truncated]\n" {
		t.Fatalf("unexpected preview %q", preview)
	}
}

func TestLongNotification(t *testing.T) {
	title := strings.Repeat("🐴&", 3000)
	ev := &PushEvent{Before: "a", After: "b", Commits: []Commit{{ID: "b", Message: title}}}
	parts := preparePush(ev).messages(diffStats{Files: 1}, "summary")
	for _, part := range parts {
		if visibleLength(part) > tgMaxMessageChars {
			t.Fatal("oversized message")
		}
	}
	text := strings.Join(parts, "")
	if len(parts) != 2 || !strings.Contains(text, html.EscapeString(title)) || !strings.HasSuffix(text, "<i>summary</i>") {
		t.Fatal("lost title or summary")
	}
}

func BenchmarkPush(b *testing.B) {
	for _, tc := range []struct {
		name  string
		files int
		pairs int
	}{{"Typical", 4, 80}, {"Wide", 100, 130}} {
		patchText := "@@ -1 +1 @@\n" + strings.Repeat("-    previous := config.Get(\"old\")\n+    current := config.Get(\"new\")\n", tc.pairs)
		file, err := json.Marshal(map[string]string{"diff": patchText, "new_path": "config.go"})
		if err != nil {
			b.Fatal(err)
		}
		compare := `{"diffs":[` + strings.Repeat(string(file)+",", tc.files-1) + string(file) + "]}"
		recent := "[" + strings.Repeat(`{"title":"update config","committed_date":"2026-01-01T00:00:00Z"},`, 19) + `{"title":"initial"}]`
		s := testRelay(func(r *http.Request) string {
			switch path.Base(r.URL.Path) {
			case "compare":
				return compare
			case "commits":
				return recent
			case "completions":
				return `{"choices":[{"message":{"content":"update config"}}]}`
			case "sendMessage":
				return `{"ok":true}`
			default:
				b.Errorf("unexpected request %s", r.URL)
				return `{"ok":true}`
			}
		})
		ev := &PushEvent{Before: "abc", After: "def", Ref: "refs/heads/main", TotalCommitsCount: 1, Commits: []Commit{{ID: "def", Message: "update config"}}}
		for _, mode := range []string{"Summary", "Plain"} {
			b.Run(tc.name+"/"+mode, func(b *testing.B) {
				s.cfg.OpenRouterEnabled = mode == "Summary"
				b.ReportAllocs()
				for b.Loop() {
					if err := s.processPush(b.Context(), ev); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
