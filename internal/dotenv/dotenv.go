// Package dotenv loads KEY=VALUE pairs from a .env file into the process
// environment. It exists so a developer's local .env is picked up at boot
// without an aliasing layer or a shell wrapper.
//
// The supported syntax is blank lines, # comments, and KEY=VALUE pairs.
// A value may be wrapped in matching single or double quotes. Outside a
// quoted value, whitespace followed by # starts a trailing comment.
// Duplicate keys and malformed assignments are errors.
package dotenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode"
)

// Load reads the file at path and exports each pair into the process
// environment. Variables already present in the environment -- even
// set-but-empty ones -- always win over the file, so a real deployment's
// platform-provided configuration is never shadowed by a stray .env on
// disk. A missing file is not an error; a malformed one is, and nothing
// from a malformed file is applied.
//
// Errors carry the path and a line number, never the line's content: a
// .env line is exactly where a secret lives, and these errors flow
// straight into the boot log.
func Load(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("dotenv: reading %s failed", path)
	}

	// Validate the whole file before touching the environment: a file with
	// an error on line 2 must not have already exported line 1.
	type pair struct{ key, value string }
	var pairs []pair
	seen := make(map[string]bool)
	for i, line := range strings.Split(string(data), "\n") {
		lineNo := i + 1
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, rawValue, found := strings.Cut(line, "=")
		if !found {
			return fmt.Errorf("dotenv: %s line %d: not a KEY=VALUE pair", path, lineNo)
		}
		key = strings.TrimSpace(key)
		if !validKey(key) {
			return fmt.Errorf("dotenv: %s line %d: invalid variable name", path, lineNo)
		}
		if seen[key] {
			return fmt.Errorf("dotenv: %s line %d: duplicate variable %s", path, lineNo, key)
		}
		seen[key] = true

		value, err := parseValue(rawValue)
		if err != nil {
			return fmt.Errorf("dotenv: %s line %d: %w", path, lineNo, err)
		}
		pairs = append(pairs, pair{key, value})
	}

	for _, p := range pairs {
		if _, set := os.LookupEnv(p.key); set {
			continue
		}
		if err := os.Setenv(p.key, p.value); err != nil {
			return fmt.Errorf("dotenv: setting %s failed", p.key)
		}
	}
	return nil
}

// validKey reports whether key is a POSIX-style variable name:
// [A-Za-z_][A-Za-z0-9_]*.
func validKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		switch {
		case r == '_', 'A' <= r && r <= 'Z', 'a' <= r && r <= 'z':
		case '0' <= r && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// parseValue keeps quoted content literal and ends a bare value at the
// first hash preceded by whitespace.
func parseValue(raw string) (string, error) {
	value := strings.TrimLeftFunc(raw, unicode.IsSpace)
	if value == "" {
		return "", nil
	}
	if value[0] == '"' || value[0] == '\'' {
		return quotedValue(value)
	}

	space := len(value) < len(raw)
	for i, r := range value {
		if r == '#' && space {
			return strings.TrimSpace(value[:i]), nil
		}
		space = unicode.IsSpace(r)
	}
	return value, nil
}

func quotedValue(value string) (string, error) {
	for i := 1; i < len(value); i++ {
		if value[i] != value[0] {
			continue
		}
		tail := value[i+1:]
		rest := strings.TrimLeftFunc(tail, unicode.IsSpace)
		if rest == "" || (len(rest) < len(tail) && strings.HasPrefix(rest, "#")) {
			return value[1:i], nil
		}
	}
	return "", errors.New("unterminated quoted value")
}
