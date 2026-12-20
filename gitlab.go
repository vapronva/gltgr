package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const commitDiffPerPage = 100

type DiffEntry struct {
	OldPath     string
	NewPath     string
	NewFile     bool
	DeletedFile bool
	RenamedFile bool
	Collapsed   bool
	TooLarge    bool
	Diff        patch
}

type patch []byte

func (p *patch) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var err error
	*p, err = jsontext.AppendUnquote((*p)[:0], data)
	return err
}

type changes struct {
	stats     diffStats
	decoded   bool
	paths     []string
	preview   []string
	truncated bool
	remaining int
	maxBytes  int
}

func (c *changes) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	start, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if start.Kind() != '[' {
		return errors.New("expected a GitLab diff array")
	}
	var file DiffEntry
	for dec.PeekKind() != ']' {
		file = DiffEntry{Diff: file.Diff[:0]}
		if err := json.UnmarshalDecode(dec, &file); err != nil {
			return err
		}
		c.stats.add(file)
		if c.maxBytes > 0 {
			c.addPreview(file)
		}
	}
	c.decoded = true
	_, err = dec.ReadToken()
	return err
}

type diffStats struct {
	Additions   int `json:"additions"`
	Deletions   int `json:"deletions"`
	Files       int `json:"files_changed"`
	partial     bool
	unavailable bool
}

func (s *Server) gitlab(ctx context.Context, path string, out any) (http.Header, error) {
	return s.request(ctx, s.cfg.GitlabBaseURL+path, http.Header{"Private-Token": {s.cfg.GitlabToken}}, nil, defaultHTTPTimeout, out)
}

func (s *Server) commitStats(ctx context.Context, ev *PushEvent, from string) *diffStats {
	if ev.Project.PathWithNamespace == "" {
		return nil
	}
	query := fmt.Sprintf(`{
 project(fullPath: %q) {
  id
  repository {
   commit(ref: %q) {
    parentSha
    diffStatsSummary { additions deletions files_changed: fileCount }
   }
  }
 }
}`, ev.Project.PathWithNamespace, ev.After)
	var reply struct {
		Errors []struct{}
		Data   struct {
			Project struct {
				ID         string
				Repository struct {
					Commit struct {
						ParentSHA        string
						DiffStatsSummary *diffStats
					}
				}
			}
		}
	}
	if _, err := s.gitlab(ctx, "/api/graphql?query="+url.QueryEscape(query), &reply); err != nil {
		s.log.Debug().Err(err).Msg("commit stats unavailable")
		return nil
	}
	project := reply.Data.Project
	commit := project.Repository.Commit
	stats := commit.DiffStatsSummary
	if len(reply.Errors) > 0 || stats == nil {
		s.log.Debug().Msg("no GraphQL commit stats")
		return nil
	}
	if stats.Files == 0 || from != "" && commit.ParentSHA != from {
		return nil
	}
	if project.ID != fmt.Sprintf("gid://gitlab/Project/%d", ev.ProjectID) {
		return nil
	}
	return stats
}

func (s *Server) fetchDiffs(ctx context.Context, ev *PushEvent, from string) (changes, error) {
	var diffs changes
	if s.cfg.OpenRouterEnabled {
		diffs.remaining = s.cfg.DiffMaxLinesAI
		diffs.maxBytes = s.cfg.DiffMaxBytesPerFile
	}
	single := from == "" || from == ev.Before && ev.TotalCommitsCount == 1
	if single && !s.cfg.OpenRouterEnabled {
		if stats := s.commitStats(ctx, ev, from); stats != nil {
			return changes{stats: *stats}, nil
		}
	}
	err := s.readDiff(ctx, ev, from, &diffs)
	if !s.cfg.OpenRouterEnabled || !single || from != "" && err == nil && !diffs.stats.partial {
		return diffs, err
	}
	stats := s.commitStats(ctx, ev, from)
	if stats == nil {
		return diffs, err
	}
	if err != nil {
		diffs = changes{}
	}
	diffs.truncated = diffs.truncated || *stats != diffs.stats
	diffs.stats = *stats
	return diffs, nil
}

func (s *Server) readDiff(ctx context.Context, ev *PushEvent, from string, diffs *changes) error {
	repo := fmt.Sprintf("/api/v4/projects/%d/repository/", ev.ProjectID)
	if from != "" {
		cmp := struct {
			Diffs    *changes `json:"diffs"`
			TimedOut bool     `json:"compare_timeout"`
		}{Diffs: diffs}
		path := fmt.Sprintf("compare?from=%s&to=%s&unidiff=true&straight=%t", url.QueryEscape(from), url.QueryEscape(ev.After), !isZeroSHA(ev.Before))
		if _, err := s.gitlab(ctx, repo+path, &cmp); err != nil {
			return err
		}
		if !diffs.decoded || cmp.TimedOut && diffs.stats.Files == 0 {
			return errors.New("incomplete GitLab comparison")
		}
		diffs.stats.partial = diffs.stats.partial || cmp.TimedOut
		return nil
	}
	for page := 1; ; page++ {
		path := fmt.Sprintf("commits/%s/diff?per_page=%d&page=%d", url.PathEscape(ev.After), commitDiffPerPage, page)
		before := diffs.stats.Files
		h, err := s.gitlab(ctx, repo+path, diffs)
		if err != nil {
			return err
		}
		if h.Get("X-Next-Page") != "" || strings.Contains(h.Get("Link"), `rel="next"`) {
			continue
		}
		if h.Values("X-Next-Page") != nil || diffs.stats.Files-before < commitDiffPerPage {
			return nil
		}
	}
}

type repoCommit struct {
	Title         string `json:"title"`
	CommittedDate string `json:"committed_date,omitempty"`
}

func (s *Server) fetchRecentCommits(ctx context.Context, projectID int, ref string) ([]repoCommit, error) {
	path := fmt.Sprintf("/api/v4/projects/%d/repository/commits?ref_name=%s&per_page=20", projectID, url.QueryEscape(ref))
	var cs []repoCommit
	if _, err := s.gitlab(ctx, path, &cs); err != nil {
		return nil, err
	}
	for i := range cs {
		cs[i].CommittedDate = formatTS(cs[i].CommittedDate)
	}
	return cs, nil
}

func isZeroSHA(sha string) bool {
	return sha != "" && strings.Trim(sha, "0") == ""
}

type push struct {
	*PushEvent
	kind       string
	name       string
	from       string
	link       string
	note       string
	receivedAt time.Time
}

func preparePush(ev *PushEvent) push {
	p := push{PushEvent: ev, kind: "ref", name: ev.Ref, from: ev.Before, receivedAt: time.Now()}
	if name, ok := strings.CutPrefix(ev.Ref, "refs/heads/"); ok {
		p.kind, p.name = "branch", name
	}
	if name, ok := strings.CutPrefix(ev.Ref, "refs/tags/"); ok {
		p.kind, p.name = "tag", name
	}
	dots := ".."
	if isZeroSHA(ev.After) {
		return p
	}
	if isZeroSHA(ev.Before) {
		p.from = ev.Project.DefaultBranch
		if p.from == "" || p.kind == "branch" && p.from == p.name {
			p.from = ""
			p.link = telegramLink(ev.Project.WebURL+"/-/commit/"+ev.After, "latest commit")
			p.note = fmt.Sprintf("new %s with no diff base; diff and stats cover only the latest commit, though %d commit(s) were pushed", p.kind, ev.TotalCommitsCount)
			return p
		}
		dots = "..."
		p.note = fmt.Sprintf("new %s; diff shown is %s relative to default branch %s", p.kind, p.kind, p.from)
	}
	href := fmt.Sprintf("%s/-/compare/%s%s%s?from_project_id=%d", ev.Project.WebURL, url.PathEscape(p.from), dots, ev.After, ev.ProjectID)
	p.link = telegramLink(href, "full diff")
	return p
}

func (stats *diffStats) add(file DiffEntry) {
	stats.Files++
	stats.partial = stats.partial || file.Collapsed || file.TooLarge
	inHunk := false
	for line := range bytes.Lines(file.Diff) {
		if !inHunk {
			inHunk = bytes.HasPrefix(line, []byte("@@ "))
			continue
		}
		switch line[0] {
		case '+':
			stats.Additions++
		case '-':
			stats.Deletions++
		}
	}
}

func diffPathLabel(d DiffEntry) string {
	switch {
	case d.DeletedFile:
		return d.OldPath + " (deleted)"
	case d.NewFile:
		return d.NewPath + " (new)"
	case d.RenamedFile:
		return d.OldPath + " → " + d.NewPath
	default:
		return d.NewPath
	}
}
