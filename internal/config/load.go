package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// envVarPattern matches `${env.NAME}`, and `$${env.NAME}`: the doubled dollar is the
// escape, which yields the literal text `${env.NAME}` without looking NAME up (for prose
// that mentions the syntax, such as a classifier example).
var envVarPattern = regexp.MustCompile(`\$?\$\{env\.([A-Za-z_][A-Za-z0-9_]*)\}`)

// LoadOptions customizes config loading (primarily for tests & dry-run linting).
type LoadOptions struct {
	LookupEnv       func(string) (string, bool)
	AllowMissingEnv bool
}

// LoadFile reads, expands `${env.VAR}` (`$${env.VAR}` escapes it), decodes, applies defaults, and validates a YAML config file.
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

	usedPlaceholder := false
	if err := expandEnvNodes(&doc, lookup, opts.AllowMissingEnv, &usedPlaceholder); err != nil {
		return nil, err
	}

	var cfg Config
	if doc.Kind != 0 {
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		if err := enc.Encode(&doc); err != nil {
			return nil, fmt.Errorf("re-encode expanded yaml: %w", err)
		}
		if err := enc.Close(); err != nil {
			return nil, fmt.Errorf("close yaml encoder: %w", err)
		}
		dec := yaml.NewDecoder(&buf)
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("decode config: %w", err)
		}
	}
	cfg.HasPlaceholderEnv = usedPlaceholder

	applyDefaults(&cfg)

	if err := Validate(&cfg); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func expandEnvNodes(node *yaml.Node, lookup func(string) (string, bool), allowMissing bool, usedPlaceholder *bool) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && strings.Contains(node.Value, "${env.") {
		var missing []string
		expanded := envVarPattern.ReplaceAllStringFunc(node.Value, func(match string) string {
			if strings.HasPrefix(match, "$$") {
				return match[1:] // escaped: keep the literal `${env.NAME}`
			}
			sub := envVarPattern.FindStringSubmatch(match)
			name := sub[1]
			val, ok := lookup(name)
			if !ok || val == "" {
				if allowMissing {
					*usedPlaceholder = true
					return "placeholder-" + name
				}
				missing = append(missing, name)
				return match
			}
			return val
		})
		if len(missing) > 0 {
			return fmt.Errorf("line %d: missing or empty required environment variable(s): %s", node.Line, strings.Join(missing, ", "))
		}
		node.Value = expanded
	}
	for _, child := range node.Content {
		if err := expandEnvNodes(child, lookup, allowMissing, usedPlaceholder); err != nil {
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
	if cfg.Server.Timeouts.TTFTPer1kTokens.Duration == 0 {
		cfg.Server.Timeouts.TTFTPer1kTokens.Duration = 500 * time.Millisecond
	}
	if cfg.Server.Timeouts.NonStream.Duration == 0 {
		cfg.Server.Timeouts.NonStream.Duration = 10 * time.Minute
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
	if cfg.Telemetry.OTLP.ServiceName == "" {
		cfg.Telemetry.OTLP.ServiceName = "marv"
	}

	if cfg.Dashboard.SessionTTL.Duration == 0 {
		cfg.Dashboard.SessionTTL.Duration = 12 * time.Hour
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

	for id, p := range cfg.Providers {
		if p == nil {
			continue
		}
		// Canonicalise endpoint engine and dialect declarations so later comparisons are exact:
		// names are trimmed and lower-cased, and per-dialect URLs get the same normalisation as base_url.
		p.Endpoint.Engine = normalizeDialectName(p.Endpoint.Engine)
		for i, d := range p.Endpoint.Dialects {
			p.Endpoint.Dialects[i] = normalizeDialectName(d)
		}
		p.Endpoint.DialectBaseURLs = normalizeDialectMap(p.Endpoint.DialectBaseURLs, NormalizeBaseURL)
		p.Endpoint.DialectAuth = normalizeDialectMap(p.Endpoint.DialectAuth, normalizeDialectName)
		if p.Endpoint.Dialects == nil {
			switch {
			case id == "anthropic":
				p.Endpoint.Dialects = []string{"anthropic"}
			case id == "typesafe", p.Endpoint.Engine == EngineOllaya:
				p.Endpoint.Dialects = []string{DialectTypeSafe}
			default:
				p.Endpoint.Dialects = []string{"openai"}
			}
		}
		if p.Endpoint.BaseURL == "" {
			switch id {
			case "anthropic":
				p.Endpoint.BaseURL = "https://api.anthropic.com"
			case "openai":
				p.Endpoint.BaseURL = "https://api.openai.com"
			case "openrouter":
				p.Endpoint.BaseURL = "https://openrouter.ai/api"
			case "typesafe":
				p.Endpoint.BaseURL = "https://api.typesafe.ai"
			}
		}
		p.Endpoint.BaseURL = NormalizeBaseURL(p.Endpoint.BaseURL)
		if p.DiscoverInterval.Duration == 0 {
			p.DiscoverInterval.Duration = 30 * time.Second
		}
	}

	for i := range cfg.Routing.Rules {
		if !cfg.Routing.Rules[i].Scope.explicit && len(cfg.Routing.Rules[i].Scope.Keys) == 0 {
			cfg.Routing.Rules[i].Scope.All = true
		}
	}
}

func normalizeDialectName(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// normalizeDialectMap canonicalises the keys of a per-dialect map and applies
// normValue to each value. A nil map stays nil.
func normalizeDialectMap(in map[string]string, normValue func(string) string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[normalizeDialectName(k)] = normValue(v)
	}
	return out
}

// NormalizeBaseURL trims trailing slashes and a single trailing "/v1" segment so
// both "https://api.openai.com" and "https://api.openai.com/v1" (or
// "https://openrouter.ai/api/v1") append "/v1/..." without producing "/v1/v1/...".
func NormalizeBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(u, "/v1") {
		u = strings.TrimSuffix(u, "/v1")
		u = strings.TrimRight(u, "/")
	}
	return u
}

// UnimplementedWarnings reports configured sections that are parsed by the v1
// schema but not yet active in this build, so operators are warned at startup.
// Nothing qualifies at present: OTLP export and sessions.escalation_policy
// 'reclassify_on_trigger' are both implemented. The hook stays for the next one.
func (c *Config) UnimplementedWarnings() []string {
	var warnings []string
	return warnings
}
