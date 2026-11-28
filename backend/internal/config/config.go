// Package config reads service configuration from the environment and fails fast.
package config

import (
	"fmt"
	"os"
	"strings"
)

// Required returns the variable's value or an error naming every missing variable at once.
func Required(names ...string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	var missing []string
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			out[n] = v
		} else {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required environment: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// Default returns the variable's value, or def when unset.
func Default(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// List splits a comma-separated value, dropping blanks.
func List(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
