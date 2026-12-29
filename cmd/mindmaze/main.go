// Command mindmaze is the server a team's memory clients share notes through.
//
//	mindmaze serve
//	mindmaze invite <user-id> <display name> [owner]
//	mindmaze open <user-id> [team]
//	mindmaze revoke <user-id>
//	mindmaze login <user-id> <name at the proxy>
//	mindmaze add <team> <user-id>...
//	mindmaze remove <team> <user-id>
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/mrsufgi/mindmaze/internal/config"
	"github.com/mrsufgi/mindmaze/internal/delivery/claudemem"
	"github.com/mrsufgi/mindmaze/internal/delivery/mcp"
	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/embedding"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

var errUsage = errors.New("usage: mindmaze serve | invite <user-id> <display name> [owner] | open <user-id> [team] | revoke <user-id>" +
	" | login <user-id> <name at the proxy> | add <team> <user-id>... | remove <team> <user-id>")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var model postgres.Model
	if args[0] == "serve" && cfg.ModelDir != "" {
		if model, err = embedding.Open(cfg.ModelDir); err != nil {
			return err
		}
	}
	// Nothing closes the store. That would wait for every open query, and the end of the process does it at once.
	store, err := postgres.Open(ctx, cfg.DatabaseURL, model)
	if err != nil {
		return err
	}
	team, err := store.Migrate(ctx, cfg.TeamName)
	if err != nil {
		return err
	}

	return command(ctx, cfg, store, team, args)
}

func command(ctx context.Context, cfg *config.Config, store *postgres.Store, team memory.Team, args []string) error {
	switch name := args[0]; {
	case name == "serve" && len(args) == 1:
		return serve(ctx, cfg, store, team)
	case name == "invite" && (len(args) == 3 || len(args) == 4):
		return invite(ctx, cfg, store, args[1:])
	case name == "open" && (len(args) == 2 || len(args) == 3):
		teamName := ""
		if len(args) == 3 {
			teamName = args[2]
		}
		return openOlder(ctx, store, args[1], teamName)
	case name == "add" && len(args) >= 3:
		return store.Add(ctx, args[1], args[2:])
	case name == "remove" && len(args) == 3:
		return store.Remove(ctx, args[1], args[2])
	case name == "login" && len(args) == 3:
		return store.SetLogin(ctx, args[1], args[2])
	case name == "revoke" && len(args) == 2:
		return store.Revoke(ctx, args[1])
	}
	return errUsage
}

func openOlder(ctx context.Context, store *postgres.Store, memberID, teamName string) error {
	notes, entries, err := store.OpenOlder(ctx, memberID, teamName)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(os.Stdout, "opened %d notes and %d work list entries\n", notes, entries)
	return err
}

func invite(ctx context.Context, cfg *config.Config, store *postgres.Store, args []string) error {
	member := memory.Member{ID: args[0], Name: args[1], Role: "member"}
	if len(args) == 3 {
		member.Role = args[2]
	}
	link, err := claudemem.Invite(ctx, store, cfg.PublicURL, member)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, link)
	return err
}

func serve(ctx context.Context, cfg *config.Config, store *postgres.Store, team memory.Team) error {
	log, err := cfg.BuildLogger()
	if err != nil {
		return err
	}
	defer func() { _ = log.Sync() }()
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", net.JoinHostPort(cfg.Host, cfg.Port))
	if err != nil {
		return fmt.Errorf("listening: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", claudemem.New(store, team, cfg.PublicURL, cfg.ProjectorSecret, cfg.LoginHeader, log).Handler())
	reader := mcp.New(store, cfg.PublicURL, log)
	mux.Handle("/api/mcp", reader)
	mux.Handle("/api/join", reader)
	server := &http.Server{
		Handler:           mux,
		ErrorLog:          zap.NewStdLog(log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	if cfg.ModelDir != "" {
		go keepVectors(ctx, store, log)
	}
	log.Info("ready", zap.String("url", "http://"+listener.Addr().String()))
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	select {
	case err = <-failed:
		return fmt.Errorf("serving: %w", err)
	case <-ctx.Done():
	}
	// The signal ended ctx, and open requests still get time to finish.
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err = server.Shutdown(grace); err != nil {
		return fmt.Errorf("stopping: %w", err)
	}
	return nil
}

// keepVectors makes the vectors that are missing, the latest notes first, until ctx ends. It uses one processor.
func keepVectors(ctx context.Context, store *postgres.Store, log *zap.Logger) {
	for ctx.Err() == nil {
		made, err := store.FillVectors(ctx)
		if err != nil && ctx.Err() == nil {
			log.Error("vectors_failed", zap.String("error", postgres.ErrorCode(err)))
		}
		if made == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}
