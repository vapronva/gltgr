package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/rs/zerolog"
)

const (
	errBodyPreviewBytes = 512
	recentCommitsCount  = 20
	commitDiffPerPage   = 100
)

type CompareResponse struct {
	Diffs    []DiffEntry `json:"diffs"`
	TimedOut bool        `json:"compare_timeout"`
}

type DiffEntry struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	NewFile     bool   `json:"new_file"`
	DeletedFile bool   `json:"deleted_file"`
	RenamedFile bool   `json:"renamed_file"`
	Collapsed   bool   `json:"collapsed"`
	TooLarge    bool   `json:"too_large"`
	Diff        string `json:"diff"`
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
	if err = json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s decode: %w", what, err)
	}
	return nil
}

func (s *Server) collectDiffs(
	ctx context.Context,
	ev *PushEvent,
	refName string,
	logger zerolog.Logger,
) ([]DiffEntry, diffStats) {
	diffs, err := s.fetchDiffs(ctx, ev, refName)
	if err != nil {
		logger.Warn().Err(err).Msg("fetch diff failed; proceeding without diff")
		return nil, diffStats{unavailable: true}
	}
	return diffs, countDiffStats(diffs)
}

func (s *Server) fetchDiffs(ctx context.Context, ev *PushEvent, refName string) ([]DiffEntry, error) {
	if from := compareFrom(ev, refName); from != "" {
		return s.fetchCompare(ctx, ev.ProjectID, from, ev.After, isStraightCompare(ev))
	}
	if len(ev.Commits) == 0 {
		return nil, nil
	}
	return s.fetchCommitDiff(ctx, ev.ProjectID, ev.After)
}

func (s *Server) fetchCommitDiff(ctx context.Context, projectID int, sha string) ([]DiffEntry, error) {
	var diffs []DiffEntry
	for page := 1; ; page++ {
		u := fmt.Sprintf(
			"%s/api/v4/projects/%d/repository/commits/%s/diff?per_page=%d&page=%d",
			s.cfg.GitlabBaseURL, projectID, url.PathEscape(sha), commitDiffPerPage, page,
		)
		var entries []DiffEntry
		if err := s.gitlabGetJSON(ctx, u, "commit diff", &entries); err != nil {
			return nil, err
		}
		diffs = append(diffs, entries...)
		if len(entries) < commitDiffPerPage {
			return diffs, nil
		}
	}
}

func (s *Server) fetchCompare(
	ctx context.Context,
	projectID int,
	from, to string,
	straight bool,
) ([]DiffEntry, error) {
	u := fmt.Sprintf(
		"%s/api/v4/projects/%d/repository/compare?from=%s&to=%s&unidiff=true&straight=%t",
		s.cfg.GitlabBaseURL, projectID, url.QueryEscape(from), url.QueryEscape(to), straight,
	)
	var cmpResp CompareResponse
	if err := s.gitlabGetJSON(ctx, u, "compare", &cmpResp); err != nil {
		return nil, err
	}
	if cmpResp.TimedOut {
		return nil, errors.New("compare timed out on the GitLab side")
	}
	return cmpResp.Diffs, nil
}

type repoCommit struct {
	Title         string `json:"title"`
	CommittedDate string `json:"committed_date"`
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

func countDiffStats(diffs []DiffEntry) diffStats {
	stats := diffStats{files: len(diffs)}
	for _, d := range diffs {
		stats.partial = stats.partial || d.Collapsed || d.TooLarge
		inHunk := false
		for ln := range strings.SplitSeq(d.Diff, "\n") {
			switch {
			case strings.HasPrefix(ln, "@@ "):
				inHunk = true
			case !inHunk:
				continue
			case strings.HasPrefix(ln, "+"):
				stats.additions++
			case strings.HasPrefix(ln, "-"):
				stats.deletions++
			}
		}
	}
	return stats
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
