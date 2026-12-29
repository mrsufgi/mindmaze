// Package config reads the settings and builds the logger.
package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/viper"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Config is every setting, each from the environment variable of the same name.
type Config struct {
	DatabaseURL string `mapstructure:"database_url"`
	// PublicURL is the address clients reach the server at, behind the reverse proxy.
	PublicURL string `mapstructure:"public_url"`
	// ProjectorSecret is shared with the claude-mem sync service, which sends it with every page of notes.
	ProjectorSecret string `mapstructure:"cmem_internal_projector_secret"`
	// LoginHeader is where the reverse proxy puts who is signed in to it. Without it links to pictures need a token.
	LoginHeader string `mapstructure:"login_header"`
	TeamName    string `mapstructure:"team_name"`
	// ModelDir holds the files of the embedding model. Without it notes are searched by their words only.
	ModelDir string `mapstructure:"model_dir"`
	Host     string `mapstructure:"host"`
	Port     string `mapstructure:"port"`
	LogLevel string `mapstructure:"log_level"`
}

// Load reads the environment and refuses to start on a missing setting.
func Load() (*Config, error) {
	v := viper.New()
	v.AutomaticEnv()
	v.SetDefault("team_name", "Team")
	v.SetDefault("host", "127.0.0.1")
	v.SetDefault("port", "8787")
	v.SetDefault("log_level", "info")
	for _, key := range []string{
		"database_url", "public_url", "cmem_internal_projector_secret", "login_header", "team_name", "model_dir", "host", "port", "log_level",
	} {
		if err := v.BindEnv(key); err != nil {
			return nil, fmt.Errorf("binding %s: %w", key, err)
		}
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling config: %w", err)
	}
	for _, setting := range []struct{ name, value string }{
		{"DATABASE_URL", cfg.DatabaseURL},
		{"PUBLIC_URL", cfg.PublicURL},
		// An empty secret would let anyone write notes.
		{"CMEM_INTERNAL_PROJECTOR_SECRET", cfg.ProjectorSecret},
	} {
		if setting.value == "" {
			return nil, errors.New(setting.name + " is required")
		}
	}
	cfg.PublicURL = strings.TrimRight(cfg.PublicURL, "/")
	return &cfg, nil
}

// BuildLogger writes one JSON object per line. The message is the name of the event.
func (c *Config) BuildLogger() (*zap.Logger, error) {
	level, err := zapcore.ParseLevel(c.LogLevel)
	if err != nil {
		return nil, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	cfg := zap.NewProductionConfig()
	cfg.Level = zap.NewAtomicLevelAt(level)
	cfg.EncoderConfig.MessageKey = "event"
	cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	cfg.DisableStacktrace = true
	cfg.Sampling = nil
	log, err := cfg.Build()
	if err != nil {
		return nil, fmt.Errorf("building the logger: %w", err)
	}
	return log, nil
}
