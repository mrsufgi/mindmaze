// Package postgres keeps the team's memory in one Postgres database.
package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

var (
	//go:embed schema.sql
	schemaSQL string
	//go:embed search.sql
	searchSQL string
)

// Model turns text into 384 numbers. The numbers of texts that mean the same point the same way.
type Model interface {
	Question(text string) ([]float32, error)
	Note(text string) ([]float32, error)
}

// Store reads and writes the database.
type Store struct {
	pool *pgxpool.Pool
	// Many searches at once wait here, not on the connections of sign-in and sync.
	searches *pgxpool.Pool
	model    Model
}

// Open connects to the database. Without a model, notes are searched by their words only.
func Open(ctx context.Context, url string, model Model) (*Store, error) {
	pool, err := connect(ctx, url, 5, nil)
	if err != nil {
		return nil, err
	}
	// The client waits 10 seconds for an answer.
	searches, err := connect(ctx, url, 2, map[string]string{"statement_timeout": "10s", "work_mem": "32MB"})
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool: pool, searches: searches, model: model}, nil
}

func connect(ctx context.Context, url string, size int32, settings map[string]string) (*pgxpool.Pool, error) {
	// pgx ends the password at the first @ and then prints the rest as the name of a host.
	if strings.Contains(url, "://") && strings.Count(url, "@") > 1 {
		return nil, errors.New("DATABASE_URL: write an @ in the password as %40")
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// The error can quote the password.
		return nil, errors.New("DATABASE_URL is not a Postgres address")
	}
	cfg.MaxConns = size
	// pgx prepares every statement. A plan made for any argument would read far more than one made for these.
	cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
	// Compiling a query takes longer than running it. Postgres would, as it takes the few members for many.
	cfg.ConnConfig.RuntimeParams["jit"] = "off"
	maps.Copy(cfg.ConnConfig.RuntimeParams, settings)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connecting to the database: %w", err)
	}
	return pool, nil
}

// Migrate brings the schema up to date and returns the team, which it creates under the given name the first time.
func (s *Store) Migrate(ctx context.Context, teamName string) (memory.Team, error) {
	var team memory.Team
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, schemaSQL); err != nil {
			return fmt.Errorf("applying the schema: %w", err)
		}
		err := tx.QueryRow(ctx, `SELECT id::text, name FROM team ORDER BY created_at, id LIMIT 1`).Scan(&team.ID, &team.Name)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `INSERT INTO team (name) VALUES ($1) RETURNING id::text, name`, teamName).
				Scan(&team.ID, &team.Name)
		}
		return err
	})
	if err != nil {
		return memory.Team{}, fmt.Errorf("preparing the database: %w", err)
	}
	return team, nil
}

// ErrorCode names an error without its message, which can quote a note.
func ErrorCode(err error) string {
	if failure, ok := errors.AsType[*pgconn.PgError](err); ok {
		return failure.Code
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return "cannot_connect"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if failure, ok := errors.AsType[modelError](err); ok {
		return failure.Error()
	}
	for {
		cause := errors.Unwrap(err)
		if cause == nil {
			return fmt.Sprintf("%T", err)
		}
		err = cause
	}
}

// outlasting lets a change be saved after the caller stopped waiting. Were it undone, a slow one that is sent again
// would never be saved.
func outlasting(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
}

func lockMember(ctx context.Context, tx pgx.Tx, memberID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, memberID); err != nil {
		return fmt.Errorf("locking the member: %w", err)
	}
	return nil
}

func deleteNotes(ctx context.Context, tx pgx.Tx, memberID string, syncedOnly bool) error {
	statements := []string{`DELETE FROM work_entry WHERE user_id = $1`}
	if syncedOnly {
		// The log brings the notes back. It has no pictures, and the client sends each of them once.
		statements = append(statements, `DELETE FROM observation WHERE user_id = $1 AND doc_id NOT LIKE 'sent:%'`)
	} else {
		statements = append(statements, `DELETE FROM observation WHERE user_id = $1`, `DELETE FROM picture WHERE user_id = $1`)
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement, memberID); err != nil {
			return fmt.Errorf("deleting the notes: %w", err)
		}
	}
	return nil
}
