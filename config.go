package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"
	flag "github.com/spf13/pflag"
)

const (
	aiPersonaSummary   = "summary"
	aiPersonaDedAndrey = "ded-andrey"
)

type Config struct {
	Listen              string
	TelegramToken       string
	TelegramBaseURL     string
	TelegramChatID      string
	TelegramThreadID    int64
	GitlabBaseURL       string
	GitlabToken         string
	GitlabSigningKey    []byte
	GitlabSecretToken   string
	OpenRouterEnabled   bool
	OpenRouterBaseURL   string
	OpenRouterAPIKey    string
	OpenRouterModel     string
	OpenRouterProxyKey  string
	OpenRouterTimeout   time.Duration
	AIPersona           string
	DiffMaxLinesAI      int
	DiffMaxBytesPerFile int
	LogLevel            zerolog.Level
	LogJSON             bool
}

func loadConfig(args []string) (Config, error) {
	var cfg Config
	var signingToken, logLevel string
	flags := flag.NewFlagSet("gltgr", flag.ContinueOnError)
	flags.StringVar(&cfg.Listen, "listen", ":8080", "HTTP listen address")
	flags.StringVar(&cfg.TelegramToken, "telegram-token", "", "Telegram bot token")
	flags.StringVar(&cfg.TelegramBaseURL, "telegram-base-url", "https://api.telegram.org", "Telegram Bot API base URL")
	flags.StringVar(&cfg.TelegramChatID, "telegram-chat-id", "", "Telegram chat ID")
	flags.Int64Var(&cfg.TelegramThreadID, "telegram-thread-id", 0, "Optional forum topic ID")
	flags.StringVar(&cfg.GitlabBaseURL, "gitlab-base-url", "", "GitLab base URL (e.g., https://git.horse)")
	flags.StringVar(&cfg.GitlabToken, "gitlab-token", "", "GitLab token with read_api access")
	flags.StringVar(&signingToken, "gitlab-signing-token", "", "GitLab webhook signing token (whsec_...)")
	flags.StringVar(&cfg.GitlabSecretToken, "gitlab-secret-token", "", "Legacy secret token (X-Gitlab-Token)")
	flags.BoolVar(&cfg.OpenRouterEnabled, "ai-enabled", true, "Enable LLM diff summarisation")
	flags.StringVar(&cfg.OpenRouterBaseURL, "openrouter-base-url", "https://openrouter.ai/api/v1", "OpenRouter base URL")
	flags.StringVar(&cfg.OpenRouterAPIKey, "openrouter-api-key", "", "OpenRouter API key")
	flags.StringVar(&cfg.OpenRouterModel, "openrouter-model", "anthropic/claude-sonnet-5", "OpenRouter model ID")
	flags.StringVar(&cfg.OpenRouterProxyKey, "openrouter-proxy-key", "", "Value for the x-cmld-aig-proxy-key header")
	flags.DurationVar(&cfg.OpenRouterTimeout, "openrouter-timeout", 25*time.Second, "OpenRouter call timeout")
	flags.StringVar(&cfg.AIPersona, "ai-persona", aiPersonaSummary, "LLM persona: summary or ded-andrey")
	flags.IntVar(&cfg.DiffMaxLinesAI, "diff-max-lines-ai", 400, "Max diff lines fed to the LLM")
	flags.IntVar(&cfg.DiffMaxBytesPerFile, "diff-max-bytes-per-file", 8000, "Per-file byte cap before truncation")
	flags.StringVar(&logLevel, "log-level", "info", "log level: debug, info, warn, error")
	flags.BoolVar(&cfg.LogJSON, "log-json", false, "JSON log output")
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	if flags.NArg() > 0 {
		return cfg, errors.New("unexpected positional arguments")
	}
	if err := applyEnv(flags); err != nil {
		return cfg, err
	}
	var err error
	if cfg.LogLevel, err = zerolog.ParseLevel(logLevel); err != nil {
		return cfg, fmt.Errorf("invalid log-level %q", logLevel)
	}
	if signingToken != "" {
		cfg.GitlabSigningKey, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(signingToken, "whsec_"))
		if err != nil || len(cfg.GitlabSigningKey) == 0 {
			return cfg, errors.New("gitlab-signing-token is not valid base64")
		}
	}
	cfg.GitlabBaseURL = strings.TrimRight(cfg.GitlabBaseURL, "/")
	cfg.OpenRouterBaseURL = strings.TrimRight(cfg.OpenRouterBaseURL, "/")
	cfg.TelegramBaseURL = strings.TrimRight(cfg.TelegramBaseURL, "/")
	return cfg, cfg.validate()
}

func applyEnv(flags *flag.FlagSet) error {
	var errs error
	flags.VisitAll(func(f *flag.Flag) {
		key := strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		value := os.Getenv(key)
		if value == "" || f.Changed {
			return
		}
		if err := f.Value.Set(value); err != nil {
			errs = errors.Join(errs, fmt.Errorf("invalid %s: expected %s", key, f.Value.Type()))
		}
	})
	return errs
}

func setupLogger(cfg Config) zerolog.Logger {
	var w io.Writer = os.Stderr
	if !cfg.LogJSON {
		w = zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.RFC3339}
	}
	return zerolog.New(w).Level(cfg.LogLevel).With().Timestamp().Logger()
}

func (cfg Config) validate() error {
	var missing []string
	if cfg.TelegramToken == "" {
		missing = append(missing, "telegram-token")
	}
	if cfg.TelegramChatID == "" {
		missing = append(missing, "telegram-chat-id")
	}
	if cfg.GitlabBaseURL == "" {
		missing = append(missing, "gitlab-base-url")
	}
	if cfg.GitlabToken == "" {
		missing = append(missing, "gitlab-token")
	}
	if len(cfg.GitlabSigningKey) == 0 && cfg.GitlabSecretToken == "" {
		missing = append(missing, "gitlab-signing-token or gitlab-secret-token")
	}
	if cfg.OpenRouterEnabled && cfg.OpenRouterAPIKey == "" {
		missing = append(missing, "openrouter-api-key (or disable with --ai-enabled=false)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required config: %s", strings.Join(missing, ", "))
	}
	if cfg.DiffMaxBytesPerFile <= 0 || cfg.DiffMaxLinesAI <= 0 || cfg.OpenRouterTimeout <= 0 {
		return errors.New("diff-max-bytes-per-file, diff-max-lines-ai and openrouter-timeout must be > 0")
	}
	if _, ok := systemPromptFor(cfg.AIPersona); cfg.OpenRouterEnabled && !ok {
		return fmt.Errorf("invalid ai-persona %q: must be %q or %q", cfg.AIPersona, aiPersonaSummary, aiPersonaDedAndrey)
	}
	return nil
}
