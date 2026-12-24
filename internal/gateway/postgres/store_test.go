package postgres_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

func TestABadAddressIsRefusedWithoutItsPassword(t *testing.T) {
	for _, url := range []string{
		"postgres://mm:SECRET1@SECRET2@db:5432/mm",
		"postgres://mm:SECRET1@db:port/mm",
		"host=db user=mm password = SECRET1 port=x",
	} {
		_, err := postgres.Open(t.Context(), url, nil)
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("error = %v", err)
		}
	}
}

func TestAnUnreachableDatabaseHasAName(t *testing.T) {
	store, err := postgres.Open(t.Context(), "postgres://mm@127.0.0.1:1/mm", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Status(t.Context(), "dana")
	if code := postgres.ErrorCode(err); code != "cannot_connect" {
		t.Errorf("code = %q for %v", code, errors.Unwrap(err))
	}
}
