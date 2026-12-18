package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	flag "github.com/spf13/pflag"
)

const (
	defaultHTTPTimeout    = 30 * time.Second
	maxWebhookBodyBytes   = 8 << 20
	webhookReplayWindow   = 5 * time.Minute
	shutdownTimeout       = 15 * time.Second
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 30 * time.Second
	httpWriteTimeout      = 30 * time.Second
	httpIdleTimeout       = 120 * time.Second
	maxConcurrentPushes   = 16
)

type PushEvent struct {
	ObjectKind        string   `json:"object_kind"`
	EventName         string   `json:"event_name"`
	Before            string   `json:"before"`
	After             string   `json:"after"`
	Ref               string   `json:"ref"`
	UserName          string   `json:"user_name"`
	UserUsername      string   `json:"user_username"`
	ProjectID         int      `json:"project_id"`
	Project           Project  `json:"project"`
	Commits           []Commit `json:"commits"`
	TotalCommitsCount int      `json:"total_commits_count"`
}

type Project struct {
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
	DefaultBranch     string `json:"default_branch"`
}

type Commit struct {
	ID        string `json:"id"`
	Message   string `json:"message"`
	Title     string `json:"title"`
	Timestamp string `json:"timestamp"`
	URL       string `json:"url"`
	Author    struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"author"`
}

type Server struct {
	cfg      Config
	client   *http.Client
	aiClient *http.Client
	log      zerolog.Logger
	sem      chan struct{}
}

func newServer(cfg Config, logger zerolog.Logger) *Server {
	return &Server{
		cfg:      cfg,
		client:   &http.Client{Timeout: defaultHTTPTimeout},
		aiClient: &http.Client{},
		log:      logger,
		sem:      make(chan struct{}, maxConcurrentPushes),
	}
}

func (s *Server) enrichTimeout() time.Duration {
	return defaultHTTPTimeout + s.cfg.OpenRouterTimeout
}

func (s *Server) pushTimeout() time.Duration {
	return s.enrichTimeout() + defaultHTTPTimeout
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /gitlab", s.handleWebhook)
	mux.HandleFunc(
		"GET /healthz",
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) },
	)
	return mux
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if !s.verifyAuth(r.Header, body) {
		s.log.Warn().Str("remote", r.RemoteAddr).Msg("webhook auth failed")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	event := r.Header.Get("X-Gitlab-Event")
	if event == "" {
		http.Error(w, "missing X-Gitlab-Event", http.StatusBadRequest)
		return
	}
	var ev PushEvent
	if err = json.Unmarshal(body, &ev); err != nil {
		s.log.Error().Err(err).Msg("unmarshal push event")
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	if !isPushEvent(event, &ev) {
		s.log.Debug().
			Str("event", event).
			Str("event_name", ev.EventName).
			Msg("ignored event type")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	select {
	case s.sem <- struct{}{}:
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	go s.runPush(&ev)
}

func (s *Server) runPush(ev *PushEvent) {
	defer func() { <-s.sem }()
	defer s.recoverPush(ev)
	ctx, cancel := context.WithTimeout(context.Background(), s.pushTimeout())
	defer cancel()
	if err := s.processPush(ctx, ev); err != nil {
		s.log.Error().
			Err(err).
			Str("project", ev.Project.PathWithNamespace).
			Msg("process push failed")
	}
}

func (s *Server) recoverPush(ev *PushEvent) {
	if rec := recover(); rec != nil {
		s.log.Error().
			Interface("panic", rec).
			Str("project", ev.Project.PathWithNamespace).
			Msg("recovered panic while processing push")
	}
}

func isPushEvent(header string, ev *PushEvent) bool {
	switch header {
	case "Push Hook", "Tag Push Hook":
		return true
	case "System Hook":
		return ev.EventName == "push" || ev.EventName == "tag_push"
	default:
		return false
	}
}

func (s *Server) verifyAuth(h http.Header, body []byte) bool {
	if len(s.cfg.GitlabSigningKey) > 0 {
		return verifySigningToken(h, body, s.cfg.GitlabSigningKey)
	}
	if s.cfg.GitlabSecretToken != "" {
		return hmac.Equal(
			[]byte(h.Get("X-Gitlab-Token")),
			[]byte(s.cfg.GitlabSecretToken),
		)
	}
	return false
}

func verifySigningToken(h http.Header, body, key []byte) bool {
	id := h.Get("Webhook-Id")
	ts := h.Get("Webhook-Timestamp")
	sigHdr := h.Get("Webhook-Signature")
	if id == "" || ts == "" || sigHdr == "" {
		return false
	}
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	if d := time.Since(time.Unix(n, 0)); d < -webhookReplayWindow ||
		d > webhookReplayWindow {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for sig := range strings.FieldsSeq(sigHdr) {
		if hmac.Equal([]byte(sig), []byte(want)) {
			return true
		}
	}
	return false
}

func (s *Server) processPush(ctx context.Context, ev *PushEvent) error {
	receivedAt := time.Now()
	refKind, refName := parseRef(ev.Ref)
	logger := s.log.With().
		Str("project", ev.Project.PathWithNamespace).
		Str("ref", refName).
		Str("event", ev.ObjectKind).
		Int("commits", ev.TotalCommitsCount).
		Logger()
	logger.Info().Msg("processing push")
	if isZeroSHA(ev.After) {
		text := fmt.Sprintf("// [%s:%s] %s deleted",
			repoLink(ev.Project), escapeLine(refName), refKind)
		return s.sendTelegram(ctx, text)
	}
	stats, summary := s.enrichPush(ctx, ev, refKind, refName, logger, receivedAt)
	text := formatMessage(ev, refKind, refName, stats, summary)
	if err := s.sendTelegram(ctx, text); err != nil {
		return fmt.Errorf("telegram: %w", err)
	}
	logger.Info().Msg("notification sent")
	return nil
}

func (s *Server) enrichPush(
	ctx context.Context,
	ev *PushEvent,
	refKind, refName string,
	logger zerolog.Logger,
	receivedAt time.Time,
) (diffStats, string) {
	from := compareFrom(ev, refName)
	if from == "" && len(ev.Commits) == 0 {
		return diffStats{}, ""
	}
	ctx, cancel := context.WithTimeout(ctx, s.enrichTimeout())
	defer cancel()
	var recent []repoCommit
	var recentErr error
	var wg sync.WaitGroup
	if s.cfg.OpenRouterEnabled {
		wg.Go(func() {
			defer s.recoverPush(ev)
			recent, recentErr = s.fetchRecentCommits(ctx, ev.ProjectID, ev.After)
		})
	}
	diffs, err := s.fetchDiffs(ctx, ev, from)
	if diffs.stats.files == 0 {
		cancel()
	}
	wg.Wait()
	if err != nil {
		logger.Warn().Err(err).Msg("fetch diff failed; proceeding without diff")
		return diffStats{unavailable: true}, ""
	}
	if !s.cfg.OpenRouterEnabled || diffs.stats.files == 0 {
		return diffs.stats, ""
	}
	if recentErr != nil {
		logger.Warn().Err(recentErr).Msg("fetch recent commits failed")
	}
	user, err := buildUserPayload(ev, refKind, refName, diffs, recent, receivedAt)
	if err != nil {
		logger.Error().Err(err).Msg("marshal ai payload")
		return diffs.stats, ""
	}
	system, _ := systemPromptFor(s.cfg.AIPersona)
	sum, err := s.summarise(ctx, system, user)
	if err != nil {
		logger.Warn().Err(err).Msg("summarise failed")
	}
	return diffs.stats, sum
}

func parseRef(ref string) (string, string) {
	switch {
	case strings.HasPrefix(ref, "refs/heads/"):
		return "branch", strings.TrimPrefix(ref, "refs/heads/")
	case strings.HasPrefix(ref, "refs/tags/"):
		return "tag", strings.TrimPrefix(ref, "refs/tags/")
	default:
		return "ref", ref
	}
}

func main() {
	cfg, err := loadConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	logger := setupLogger(cfg)
	srv := newServer(cfg, logger)
	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.routes(),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}
	ctx, stop := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
	)
	defer stop()
	go func() {
		logger.Info().
			Str("listen", cfg.Listen).
			Str("model", cfg.OpenRouterModel).
			Bool("ai", cfg.OpenRouterEnabled).
			Str("ai_persona", cfg.AIPersona).
			Msg("gitlab-telegram-relay starting")
		if err := httpSrv.ListenAndServe(); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			logger.Fatal().Err(err).Msg("server crashed")
		}
	}()
	<-ctx.Done()
	stop()
	logger.Info().Msg("shutdown signal received")
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		logger.Error().Err(err).Msg("graceful shutdown failed")
	}
	drainCtx, stopDrain := context.WithTimeout(context.Background(), srv.pushTimeout())
	defer stopDrain()
	for range cap(srv.sem) {
		select {
		case srv.sem <- struct{}{}:
		case <-drainCtx.Done():
			logger.Warn().Msg("in-flight pushes did not drain before timeout")
			return
		}
	}
}
