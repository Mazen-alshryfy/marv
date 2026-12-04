package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestAllowMissingEnvRejectedWithoutValidate(t *testing.T) {
	var out, errBuf bytes.Buffer
	err := run(context.Background(), []string{
		"-config", filepath.Join("..", "..", "configs", "real-world.yaml"),
		"-allow-missing-env",
	}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "-validate") {
		t.Fatalf("expected -allow-missing-env rejected without -validate, got: %v", err)
	}
}

func TestValidateRealWorldAndDefaultHelmConfig(t *testing.T) {
	// 1. Validate configs/real-world.yaml with -validate -allow-missing-env.
	var out, errBuf bytes.Buffer
	err := run(context.Background(), []string{
		"-config", filepath.Join("..", "..", "configs", "real-world.yaml"),
		"-validate",
		"-allow-missing-env",
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("expected real-world.yaml valid, got: %v", err)
	}

	// 2. Extract embedded default config from charts/marv/values.yaml and verify it validates!
	valuesBytes, err := os.ReadFile(filepath.Join("..", "..", "charts", "marv", "values.yaml"))
	if err != nil {
		t.Fatalf("read charts/marv/values.yaml: %v", err)
	}
	var vals struct {
		Config string `yaml:"config"`
	}
	if err := yaml.Unmarshal(valuesBytes, &vals); err != nil {
		t.Fatalf("parse values.yaml: %v", err)
	}
	if strings.Contains(vals.Config, "allow_anonymous: true") {
		t.Fatalf("default Helm values.yaml must not enable allow_anonymous: true")
	}
	tmpCfg := filepath.Join(t.TempDir(), "helm-default.yaml")
	if err := os.WriteFile(tmpCfg, []byte(vals.Config), 0600); err != nil {
		t.Fatalf("write temp helm config: %v", err)
	}
	out.Reset()
	if err := run(context.Background(), []string{"-config", tmpCfg, "-validate", "-allow-missing-env"}, &out, &errBuf); err != nil {
		t.Fatalf("default Helm chart config failed validation: %v", err)
	}
}

func TestListenerBindFailureReturnsError(t *testing.T) {
	// Occupy a local TCP port to force ListenAndServe failure.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp port: %v", err)
	}
	defer ln.Close()

	cfgYAML := `
version: 2
server:
  listen: "` + ln.Addr().String() + `"
  admin_listen: "127.0.0.1:0"
  allow_anonymous: true
providers:
  local:
    endpoint:
      engine: llamacpp
      dialects: [openai]
      base_url: http://127.0.0.1:1
    local: true
    discover: false
`
	tmpCfg := filepath.Join(t.TempDir(), "conflict.yaml")
	if err := os.WriteFile(tmpCfg, []byte(cfgYAML), 0600); err != nil {
		t.Fatalf("write conflict.yaml: %v", err)
	}

	var out, errBuf bytes.Buffer
	err = run(context.Background(), []string{"-config", tmpCfg}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "data plane") {
		t.Fatalf("expected non-nil data plane bind error (non-zero exit), got: %v", err)
	}
}
