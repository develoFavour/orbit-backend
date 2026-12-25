package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const dotEnvFile = ".env"

// LoadDotEnv loads KEY=VALUE pairs from ".env" in the current working
// directory into the process environment. It is a local-development
// convenience: real environment variables are never overwritten, and a
// missing .env is not an error. Containers and hosted deployments keep
// passing configuration through their own environment.
func LoadDotEnv() error {
	return loadDotEnv(dotEnvFile, os.LookupEnv, os.Setenv)
}

func loadDotEnv(path string, lookup func(string) (string, bool), set func(string, string) error) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	values, err := parseDotEnv(f)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for key, value := range values {
		if _, setInEnv := lookup(key); setInEnv {
			continue
		}
		if err := set(key, value); err != nil {
			return fmt.Errorf("set %s from %s: %w", key, path, err)
		}
	}
	return nil
}

// parseDotEnv reads simple .env syntax: one KEY=VALUE per line, blank lines
// and lines starting with # ignored, optional "export " prefix, spaces around
// "=" tolerated, and optional matching single or double quotes around the
// value. Inline comments are stripped only on unquoted values.
func parseDotEnv(r io.Reader) (map[string]string, error) {
	values := make(map[string]string)
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if lineNo == 1 {
			line = strings.TrimPrefix(line, "\ufeff") // UTF-8 BOM from some Windows editors
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimSpace(rest)
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", lineNo)
		}
		key = strings.TrimSpace(key)
		if !validEnvKey(key) {
			return nil, fmt.Errorf("line %d: invalid variable name %q", lineNo, key)
		}
		values[key] = parseDotEnvValue(strings.TrimSpace(raw))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func parseDotEnvValue(raw string) string {
	if len(raw) > 0 && (raw[0] == '\'' || raw[0] == '"') {
		quote := raw[0]
		if end := strings.IndexByte(raw[1:], quote); end >= 0 {
			return raw[1 : 1+end]
		}
	}
	for _, marker := range []string{" #", "\t#"} {
		if i := strings.Index(raw, marker); i >= 0 {
			raw = raw[:i]
		}
	}
	return strings.TrimSpace(raw)
}

func validEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}
