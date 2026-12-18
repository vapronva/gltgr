package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	errBodyPreviewBytes = 512
	recentCommitsCount  = 20
	commitDiffPerPage   = 100
)

type CompareResponse struct {
	Diffs    changes `json:"diffs"`
	TimedOut bool    `json:"compare_timeout"`
}

type DiffEntry struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	NewFile     bool   `json:"new_file"`
	DeletedFile bool   `json:"deleted_file"`
	RenamedFile bool   `json:"renamed_file"`
	Collapsed   bool   `json:"collapsed"`
	TooLarge    bool   `json:"too_large"`
	Diff        patch  `json:"diff"`
}

type patch []byte

func (p *patch) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	buf, err := jsontext.AppendUnquote((*p)[:0], data)
	if err != nil {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		buf = []byte(text)
	}
	*p = buf
	return nil
}

type changes struct {
	stats     diffStats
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
	if start.Kind() == 'n' {
		return nil
	}
	if start.Kind() != '[' {
		return errors.New("expected a GitLab diff array")
	}
	var file DiffEntry
	for dec.PeekKind() != ']' {
		file = DiffEntry{Diff: file.Diff[:0]}
		if err := jsonv2.UnmarshalDecode(dec, &file); err != nil {
			return err
		}
		c.stats.add(file)
		if c.maxBytes > 0 {
			c.addPreview(file)
		}
	}
	_, err = dec.ReadToken()
	return err
}

type diffStats struct {
	additions   int
	deletions   int
	files       int
	partial     bool
	unavailable bool
}

func (s *Server) gitlabGetJSON(ctx context.Context, endpoint, what string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("%s request: %w", what, err)
	}
	req.Header.Set("Private-Token", s.cfg.GitlabToken)
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s request: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyPreviewBytes))
		return fmt.Errorf("%s %d: %s", what, resp.StatusCode, bytes.TrimSpace(b))
	}
	err = jsonv2.UnmarshalRead(resp.Body, out, json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))
	if err != nil {
		return fmt.Errorf("%s decode: %w", what, err)
	}
	return nil
}

func (s *Server) fetchDiffs(ctx context.Context, ev *PushEvent, from string) (changes, error) {
	var cmp CompareResponse
	if s.cfg.OpenRouterEnabled {
		cmp.Diffs.remaining = s.cfg.DiffMaxLinesAI
		cmp.Diffs.maxBytes = s.cfg.DiffMaxBytesPerFile
	}
	if from != "" {
		u := fmt.Sprintf(
			"%s/api/v4/projects/%d/repository/compare?from=%s&to=%s&unidiff=true&straight=%t",
			s.cfg.GitlabBaseURL, ev.ProjectID, url.QueryEscape(from), url.QueryEscape(ev.After), isStraightCompare(ev),
		)
		if err := s.gitlabGetJSON(ctx, u, "compare", &cmp); err != nil {
			return changes{}, err
		}
		if cmp.TimedOut {
			return changes{}, errors.New("compare timed out on the GitLab side")
		}
		return cmp.Diffs, nil
	}
	for page := 1; ; page++ {
		u := fmt.Sprintf(
			"%s/api/v4/projects/%d/repository/commits/%s/diff?per_page=%d&page=%d",
			s.cfg.GitlabBaseURL, ev.ProjectID, url.PathEscape(ev.After), commitDiffPerPage, page,
		)
		before := cmp.Diffs.stats.files
		if err := s.gitlabGetJSON(ctx, u, "commit diff", &cmp.Diffs); err != nil {
			return changes{}, err
		}
		if cmp.Diffs.stats.files-before < commitDiffPerPage {
			return cmp.Diffs, nil
		}
	}
}

type repoCommit struct {
	Title         string `json:"title"`
	CommittedDate string `json:"committed_date,omitempty"`
}

func (s *Server) fetchRecentCommits(ctx context.Context, projectID int, ref string) ([]repoCommit, error) {
	u := fmt.Sprintf(
		"%s/api/v4/projects/%d/repository/commits?ref_name=%s&per_page=%d",
		s.cfg.GitlabBaseURL, projectID, url.QueryEscape(ref), recentCommitsCount,
	)
	var cs []repoCommit
	if err := s.gitlabGetJSON(ctx, u, "commits", &cs); err != nil {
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

func compareFrom(ev *PushEvent, refName string) string {
	if !isZeroSHA(ev.Before) {
		return ev.Before
	}
	if ev.Project.DefaultBranch == refName {
		return ""
	}
	return ev.Project.DefaultBranch
}

func isStraightCompare(ev *PushEvent) bool {
	return !isZeroSHA(ev.Before)
}

func fullDiffURL(ev *PushEvent, refName string) string {
	from := compareFrom(ev, refName)
	if from == "" {
		return fmt.Sprintf("%s/-/commit/%s", ev.Project.WebURL, ev.After)
	}
	dots := "..."
	if isStraightCompare(ev) {
		dots = ".."
	}
	return fmt.Sprintf("%s/-/compare/%s%s%s?from_project_id=%d",
		ev.Project.WebURL, url.PathEscape(from), dots, ev.After, ev.ProjectID)
}

func (stats *diffStats) add(file DiffEntry) {
	stats.files++
	stats.partial = stats.partial || file.Collapsed || file.TooLarge
	inHunk := false
	for line := range bytes.Lines(file.Diff) {
		if !inHunk {
			inHunk = bytes.HasPrefix(line, []byte("@@ "))
			continue
		}
		switch line[0] {
		case '+':
			stats.additions++
		case '-':
			stats.deletions++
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
