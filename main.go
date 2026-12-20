package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	defaultHTTPTimeout  = 30 * time.Second
	maxWebhookBodyBytes = 25 << 20
	webhookReplayWindow = 5 * time.Minute
	maxConcurrentPushes = 16
)

type PushEvent struct {
	ObjectKind        string
	EventName         string
	Before            string
	After             string
	Ref               string
	UserName          string
	UserUsername      string
	ProjectID         int
	Project           Project
	Commits           []Commit
	TotalCommitsCount int
}

type Project struct {
	PathWithNamespace string
	WebURL            string
	DefaultBranch     string
}

type Commit struct {
	ID        string
	Message   string
	Title     string
	Timestamp string
	URL       string
	Author    struct {
		Name  string
		Email string
	}
}

type Server struct {
	cfg    Config
	client *http.Client
	log    zerolog.Logger
	sem    chan struct{}
}

func newServer(cfg Config, logger zerolog.Logger) *Server {
	return &Server{
		cfg: cfg,
		client: &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
			origin := via[0].URL
			if len(via) >= 10 || req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host {
				return http.ErrUseLastResponse
			}
			return nil
		}},
		log: logger,
		sem: make(chan struct{}, maxConcurrentPushes),
	}
}

func (s *Server) request(ctx context.Context, endpoint string, headers http.Header, body io.Reader, timeout time.Duration, out any) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errors.New("invalid request URL")
	}
	req.Header = headers
	resp, err := s.client.Do(req)
	if err != nil {
		if e, ok := errors.AsType[*url.Error](err); ok {
			return nil, e.Err
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.UnmarshalRead(resp.Body, out, json.MatchCaseInsensitiveNames(true)); err != nil {
		return nil, errors.New("invalid or incomplete JSON response")
	}
	return resp.Header, nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /gitlab", s.handleWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return mux
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes)
	var data []byte
	var err error
	if len(s.cfg.GitlabSigningKey) != 0 {
		data, err = io.ReadAll(body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
	}
	if !s.verifyAuth(r.Header, data) {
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
	if data != nil {
		err = json.Unmarshal(data, &ev, json.MatchCaseInsensitiveNames(true))
	} else {
		err = json.UnmarshalRead(body, &ev, json.MatchCaseInsensitiveNames(true))
	}
	if err != nil {
		s.log.Error().Msg("invalid push payload")
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	systemPush := event == "System Hook" && (ev.EventName == "push" || ev.EventName == "tag_push")
	if event != "Push Hook" && event != "Tag Push Hook" && !systemPush {
		s.log.Debug().Str("event", event).Str("event_name", ev.EventName).Msg("ignored event type")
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

func (s *Server) pushTimeout() time.Duration {
	return 2*defaultHTTPTimeout + s.cfg.OpenRouterTimeout
}

func (s *Server) runPush(ev *PushEvent) {
	defer func() { <-s.sem }()
	defer s.recoverPush(ev)
	ctx, cancel := context.WithTimeout(context.Background(), s.pushTimeout())
	defer cancel()
	if err := s.processPush(ctx, ev); err != nil {
		s.log.Error().Err(err).Str("project", ev.Project.PathWithNamespace).Msg("process push failed")
	}
}

func (s *Server) recoverPush(ev *PushEvent) {
	if rec := recover(); rec != nil {
		s.log.Error().Interface("panic", rec).Str("project", ev.Project.PathWithNamespace).Msg("recovered panic while processing push")
	}
}

func (s *Server) verifyAuth(h http.Header, body []byte) bool {
	key := s.cfg.GitlabSigningKey
	if len(key) == 0 {
		return s.cfg.GitlabSecretToken != "" && hmac.Equal([]byte(h.Get("X-Gitlab-Token")), []byte(s.cfg.GitlabSecretToken))
	}
	id := h.Get("Webhook-Id")
	ts := h.Get("Webhook-Timestamp")
	sigHdr := h.Get("Webhook-Signature")
	if id == "" || ts == "" || sigHdr == "" {
		return false
	}
	n, err := strconv.ParseInt(ts, 10, 64)
	age := time.Since(time.Unix(n, 0))
	if err != nil || age < -webhookReplayWindow || age > webhookReplayWindow {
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
	p := preparePush(ev)
	logger := s.log.With().
		Str("project", ev.Project.PathWithNamespace).
		Str("ref", p.name).
		Str("event", ev.ObjectKind).
		Int("commits", ev.TotalCommitsCount).
		Logger()
	logger.Info().Msg("processing push")
	if isZeroSHA(ev.After) {
		text := fmt.Sprintf("// [%s:%s] %s deleted",
			repoLink(ev.Project), escapeLine(p.name), p.kind)
		return s.sendTelegram(ctx, text)
	}
	stats, summary := s.enrichPush(ctx, p, logger)
	var failures error
	for _, text := range p.messages(stats, summary) {
		failures = errors.Join(failures, s.sendTelegram(ctx, text))
	}
	if failures != nil {
		return fmt.Errorf("telegram: %w", failures)
	}
	logger.Info().Msg("notification sent")
	return nil
}

func (s *Server) enrichPush(ctx context.Context, p push, logger zerolog.Logger) (diffStats, string) {
	ev := p.PushEvent
	if ev.Before == ev.After || p.from == "" && ev.TotalCommitsCount == 0 && len(ev.Commits) == 0 {
		return diffStats{}, ""
	}
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout+s.cfg.OpenRouterTimeout)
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
	diffs, err := s.fetchDiffs(ctx, ev, p.from)
	if err != nil || len(diffs.paths) == 0 {
		cancel()
	}
	wg.Wait()
	if err != nil {
		logger.Warn().Err(err).Msg("fetch diff failed; proceeding without diff")
		return diffStats{unavailable: true}, ""
	}
	if len(diffs.paths) == 0 {
		return diffs.stats, ""
	}
	if recentErr != nil {
		logger.Warn().Err(recentErr).Msg("fetch recent commits failed")
	}
	sum, err := s.summarise(ctx, p, diffs, recent)
	if err != nil {
		logger.Warn().Err(err).Msg("summarise failed")
	}
	return diffs.stats, sum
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
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	go func() {
		logger.Info().
			Str("listen", cfg.Listen).
			Str("model", cfg.OpenRouterModel).
			Bool("ai", cfg.OpenRouterEnabled).
			Str("ai_persona", cfg.AIPersona).
			Msg("gitlab-telegram-relay starting")
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatal().Err(err).Msg("server crashed")
		}
	}()
	<-ctx.Done()
	stop()
	logger.Info().Msg("shutdown signal received")
	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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
