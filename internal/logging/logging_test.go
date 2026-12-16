package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestNewTextInDevelopment(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "development", slog.LevelInfo)

	log.Info("server started", "addr", ":8080")

	out := buf.String()
	if !strings.Contains(out, "msg=\"server started\"") || !strings.Contains(out, "addr=:8080") {
		t.Errorf("expected text key/value log, got %q", out)
	}
}

func TestNewJSONOutsideDevelopment(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "production", slog.LevelInfo)

	log.Info("server started", "addr", ":8080")

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("expected one JSON object per line, got %q: %v", buf.String(), err)
	}
	if record["msg"] != "server started" || record["addr"] != ":8080" {
		t.Errorf("unexpected record: %v", record)
	}
}

func TestLevelFilters(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "production", slog.LevelWarn)

	log.Info("too quiet")
	log.Warn("heard")

	if strings.Contains(buf.String(), "too quiet") {
		t.Errorf("info should have been filtered at warn level: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "heard") {
		t.Errorf("warn should have been written: %q", buf.String())
	}
}
