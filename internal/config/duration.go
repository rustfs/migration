package config

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration for YAML unmarshaling and CLI/env parsing.
// In YAML, 0 or an empty/omitted value means "use the built-in default".
type Duration time.Duration

func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

func (d Duration) String() string {
	return time.Duration(d).String()
}

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		*d = 0
		return nil
	}
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a string such as 30s, 2m, or 5m")
	}
	raw := strings.TrimSpace(node.Value)
	if raw == "" || raw == "0" {
		*d = 0
		return nil
	}
	parsed, err := ParseDuration(raw)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// ParseDuration parses a Go duration string (e.g. 30s, 2m, 5m) and rejects
// bare non-zero integers whose unit would be ambiguous.
func ParseDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("duration is empty")
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use units like 30s, 2m, 5m): %w", raw, err)
	}
	return d, nil
}
