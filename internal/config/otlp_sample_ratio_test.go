package config

import (
	"strings"
	"testing"
)

func TestOTLPSampleRatio(t *testing.T) {
	load := func(ratioLine string) (*Config, error) {
		return Load([]byte(`
version: 1
server:
  allow_anonymous: true
telemetry:
  otlp:
    enabled: true
    endpoint: http://alloy.monitoring:4318
`+ratioLine+`
providers:
  p1:
    type: openai
    base_url: http://127.0.0.1:8000
`), LoadOptions{})
	}

	cfg, err := load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Telemetry.OTLP.SampleRatio != nil || cfg.Telemetry.OTLP.EffectiveSampleRatio() != 1 {
		t.Fatalf("unset sample_ratio must default to 1 (export everything), got %v", cfg.Telemetry.OTLP.EffectiveSampleRatio())
	}
	for in, want := range map[string]float64{"0": 0, "0.1": 0.1, "1": 1} {
		cfg, err := load("    sample_ratio: " + in)
		if err != nil {
			t.Fatalf("sample_ratio %s rejected: %v", in, err)
		}
		if cfg.Telemetry.OTLP.SampleRatio == nil || cfg.Telemetry.OTLP.EffectiveSampleRatio() != want {
			t.Fatalf("sample_ratio %s loaded as %v (an explicit 0 must be kept, not defaulted)", in, cfg.Telemetry.OTLP.SampleRatio)
		}
	}
	for _, bad := range []string{"-0.1", "1.5", ".nan"} {
		_, err := load("    sample_ratio: " + bad)
		if err == nil || !strings.Contains(err.Error(), "telemetry.otlp.sample_ratio") {
			t.Fatalf("sample_ratio %s: expected a validation error, got %v", bad, err)
		}
	}
}
