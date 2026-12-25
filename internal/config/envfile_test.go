package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	input := "\ufeff# leading comment\r\n" +
		"\r\n" +
		"PLAIN=value\r\n" +
		"SPACED = value with spaces \r\n" +
		"SINGLE='quoted value'\r\n" +
		"DOUBLE=\"quoted # not a comment\" # trailing comment\r\n" +
		"export EXPORTED=yes\r\n" +
		"URL=postgres://u:p@host:5432/db?sslmode=disable&x=1\r\n" +
		"INLINE=plain # comment\r\n" +
		"EMPTY=\r\n"

	got, err := parseDotEnv(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parseDotEnv: %v", err)
	}
	want := map[string]string{
		"PLAIN":    "value",
		"SPACED":   "value with spaces",
		"SINGLE":   "quoted value",
		"DOUBLE":   "quoted # not a comment",
		"EXPORTED": "yes",
		"URL":      "postgres://u:p@host:5432/db?sslmode=disable&x=1",
		"INLINE":   "plain",
		"EMPTY":    "",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d keys (%v), want %d", len(got), got, len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestParseDotEnvErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"missing equals", "NOT_A_PAIR\n", "line 1"},
		{"invalid key", "1BAD=value\n", "line 1"},
		{"bad character in key", "BAD KEY=value\n", "invalid variable name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDotEnv(strings.NewReader(tc.input)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoadDotEnvMissingFileIsNotAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	err := loadDotEnv(path,
		func(string) (string, bool) { return "", false },
		func(string, string) error { t.Fatal("set must not be called"); return nil },
	)
	if err != nil {
		t.Fatalf("missing .env: %v", err)
	}
}

func TestLoadDotEnvDoesNotOverrideRealEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("EXISTING=from-file\nNEW_KEY=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	existing := map[string]string{"EXISTING": "from-env"}
	set := map[string]string{}
	err := loadDotEnv(path,
		func(k string) (string, bool) { v, ok := existing[k]; return v, ok },
		func(k, v string) error { set[k] = v; return nil },
	)
	if err != nil {
		t.Fatalf("loadDotEnv: %v", err)
	}
	if len(set) != 1 || set["NEW_KEY"] != "from-file" {
		t.Errorf("set = %v, want only NEW_KEY from file", set)
	}
	if _, ok := set["EXISTING"]; ok {
		t.Error("existing environment variable was overridden")
	}
}
