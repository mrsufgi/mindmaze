package config_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/mrsufgi/mindmaze/internal/config"
)

func TestLoadReadsTheEnvironment(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres:///mindmaze")
	t.Setenv("PUBLIC_URL", "https://memory.example/")
	t.Setenv("CMEM_INTERNAL_PROJECTOR_SECRET", "s")
	t.Setenv("PORT", "9000")
	t.Setenv("MODEL_DIR", "/model")
	got, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := &config.Config{
		DatabaseURL: "postgres:///mindmaze", PublicURL: "https://memory.example", ProjectorSecret: "s",
		TeamName: "Team", ModelDir: "/model", Host: "127.0.0.1", Port: "9000", LogLevel: "info",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("config (-want +got):\n%s", diff)
	}
}

func TestLoadNamesTheMissingSetting(t *testing.T) {
	settings := []string{"DATABASE_URL", "PUBLIC_URL", "CMEM_INTERNAL_PROJECTOR_SECRET"}
	for _, missing := range settings {
		for _, name := range settings {
			t.Setenv(name, "set")
		}
		t.Setenv(missing, "")
		if _, err := config.Load(); err == nil || err.Error() != missing+" is required" {
			t.Errorf("without %s: error = %v", missing, err)
		}
	}
}
