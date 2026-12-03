package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

var envVarPattern = regexp.MustCompile(`\$\{env\.([A-Za-z_][A-Za-z0-9_]*)\}`)

// LoadOptions customizes config loading (primarily for tests & dry-run linting).
type LoadOptions struct {
	LookupEnv       func(string) (string, bool)
	AllowMissingEnv bool
}

// LoadFile reads, expands `${env.VAR}`, decodes, applies defaults, and validates a YAML config file.
func LoadFile(path string, opts LoadOptions) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return Load(data, opts)
}

// Load parses YAML bytes, expands `${env.VAR}` in scalar nodes, applies defaults, and validates.
func Load(data []byte, opts LoadOptions) (*Config, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	if err := expandEnvNodes(&doc, lookup, opts.AllowMissingEnv); err != nil {
		return nil, err
	}

	var cfg Config
	if err := doc.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	applyDefaults(&cfg)

	if err := Validate(&cfg); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func expandEnvNodes(node *yaml.Node, lookup func(string) (string, bool), allowMissing bool) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && strings.Contains(node.Value, "${env.") {
		var missing []string
		expanded := envVarPattern.ReplaceAllStringFunc(node.Value, func(match string) string {
			sub := envVarPattern.FindStringSubmatch(match)
			name := sub[1]
			val, ok := lookup(name)
			if !ok {
				if allowMissing {
					return "placeholder-" + name
				}
				missing = append(missing, name)
				return match
			}
			return val
		})
		if len(missing) > 0 {
			return fmt.Errorf("line %d: missing required environment variable(s): %s", node.Line, strings.Join(missing, ", "))
		}
		node.Value = expanded
	}
	for _, child := range node.Content {
		if err := expandEnvNodes(child, lookup, allowMissing); err != nil {
			return err
		}
	}
	return nil
}

func applyDefaults(cfg *Config) {
	if cfg.Server.Listen == "" {
		cfg.Server.Listen = ":8080"
	}
	if cfg.Server.AdminListen == "" {
		cfg.Server.AdminListen = "127.0.0.1:9090"
	}
	if cfg.Server.MaxNestingDepth == 0 {
		cfg.Server.MaxNestingDepth = 3
	}
	if cfg.Server.ResponseModelMode == "" {
		cfg.Server.ResponseModelMode = "requested"
	}
	if cfg.Server.Timeouts.Dial.Duration == 0 {
		cfg.Server.Timeouts.Dial.Duration = 5 * time.Second
	}
	if cfg.Server.Timeouts.TTFT.Duration == 0 {
		cfg.Server.Timeouts.TTFT.Duration = 30 * time.Second
	}
	if cfg.Server.Timeouts.StreamIdle.Duration == 0 {
		cfg.Server.Timeouts.StreamIdle.Duration = 60 * time.Second
	}
	if cfg.Server.Timeouts.Classifier.Duration == 0 {
		cfg.Server.Timeouts.Classifier.Duration = 2 * time.Second
	}
	if cfg.Server.Timeouts.HealthCheck.Duration == 0 {
		cfg.Server.Timeouts.HealthCheck.Duration = 3 * time.Second
	}

	if cfg.Telemetry.LogLevel == "" {
		cfg.Telemetry.LogLevel = "info"
	}
	if cfg.Telemetry.RingBufferMaxBytes == 0 {
		cfg.Telemetry.RingBufferMaxBytes = 64 * 1024 * 1024 // 64 MiB
	}
	if cfg.Telemetry.DebugBodyMaxBytes == 0 {
		cfg.Telemetry.DebugBodyMaxBytes = 64 * 1024 // 64 KiB
	}
	if cfg.Telemetry.Prometheus.Path == "" {
		cfg.Telemetry.Prometheus.Path = "/metrics"
	}

	if cfg.Sessions.TTL.Duration == 0 {
		cfg.Sessions.TTL.Duration = 45 * time.Minute
	}
	if cfg.Sessions.MaxEntries == 0 {
		cfg.Sessions.MaxEntries = 10000
	}
	if cfg.Sessions.EscalationPolicy == "" {
		cfg.Sessions.EscalationPolicy = "high_water_mark"
	}

	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		if p.Dialect == "" {
			if p.Type == "anthropic" {
				p.Dialect = "anthropic"
			} else {
				p.Dialect = "openai"
			}
		}
		if p.BaseURL == "" {
			switch p.Type {
			case "anthropic":
				p.BaseURL = "https://api.anthropic.com"
			case "openai":
				p.BaseURL = "https://api.openai.com"
			case "openrouter":
				p.BaseURL = "https://openrouter.ai/api"
			}
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		if p.DiscoverInterval.Duration == 0 {
			p.DiscoverInterval.Duration = 30 * time.Second
		}
	}
}
