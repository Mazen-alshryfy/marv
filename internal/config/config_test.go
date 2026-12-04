package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadRealWorldAndValidFixtures(t *testing.T) {
	validFiles := []string{
		filepath.Join("..", "..", "configs", "real-world.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-full-dsl.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-local-only-privacy.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-pruning-and-fallback.yaml"),
		filepath.Join("..", "..", "configs", "testdata", "valid-dashboard.yaml"),
	}

	for _, path := range validFiles {
		t.Run(filepath.Base(path), func(t *testing.T) {
			cfg, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
			if err != nil {
				t.Fatalf("expected valid config %s, got error: %v", path, err)
			}
			if cfg.Version != 2 {
				t.Fatalf("expected version 2, got %d", cfg.Version)
			}
			if !cfg.HasPlaceholderEnv {
				t.Fatalf("expected HasPlaceholderEnv=true when AllowMissingEnv substituted env vars")
			}
		})
	}
}

func TestRealWorldConfigDetails(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "real-world.yaml")
	cfg, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
	if err != nil {
		t.Fatalf("load real-world.yaml: %v", err)
	}

	coder := cfg.VirtualProviders["virtual"].Models["coder"]
	if coder == nil || coder.Classifier == nil {
		t.Fatalf("expected virtual/coder classifier")
	}
	if coder.Classifier.Target != "ollaya[yoshi]/jevk5:latest" {
		t.Fatalf("unexpected classifier target: %q", coder.Classifier.Target)
	}
	// Primary classifier (ollaya[yoshi]) is local, so no separate local_fallback is needed.
	if coder.Classifier.LocalFallback != "" {
		t.Fatalf("unexpected classifier local_fallback: %q", coder.Classifier.LocalFallback)
	}
	if fb := coder.Classifier.Fallbacks; len(fb) != 1 || fb[0].Target != "typesafe/jev-latest" {
		t.Fatalf("unexpected classifier fallbacks: %+v", fb)
	}

	ollaya := cfg.Providers["ollaya[yoshi]"]
	if ollaya == nil || !ollaya.Local || ollaya.Endpoint.Engine != EngineOllaya || ollaya.PrimaryDialect() != DialectTypeSafe {
		t.Fatalf("expected local ollaya[yoshi] with defaulted typesafe dialect, got %+v", ollaya)
	}

	refs := cfg.ReferencedRealModels()
	foundKimi := false
	for _, r := range refs {
		if r.String() == "openrouter/moonshotai/kimi-k3.1-pro" {
			foundKimi = true
			break
		}
	}
	if !foundKimi {
		t.Fatalf("expected openrouter/moonshotai/kimi-k3.1-pro in ReferencedRealModels(), got %v", refs)
	}

	iapetus := cfg.Providers["llamacpp[iapetus]"]
	if iapetus == nil || !iapetus.Local || len(iapetus.Keys) != 0 {
		t.Fatalf("expected keyless local provider llamacpp[iapetus], got %+v", iapetus)
	}
}

const dashboardTestBase = `version: 2
providers:
  p:
    endpoint:
      dialects: [openai]
      base_url: https://api.example.com
    local: false
    keys:
      - k
virtual_keys:
  k:
    name: K
    key: s3cret-key
routing:
  catch_all: p/model
`

// dashSessionSecret is 32 random bytes, base64-encoded — the shape the loader
// requires when the dashboard is enabled.
const dashSessionSecret = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

// dashboardValid is a complete, valid dashboard block. Negative cases below
// start from it and break exactly one field, so a newly required field cannot
// quietly make them pass for the wrong reason.
const dashboardValid = `dashboard:
  enabled: true
  base_url: https://marv.example.com
  session_secret: ` + dashSessionSecret + `
  github:
    client_id: client-1
    client_secret: shhh
  allowed_users:
    - mwp
`

func TestDashboardValidation(t *testing.T) {
	t.Run("valid enabled dashboard", func(t *testing.T) {
		cfg, err := Load([]byte(dashboardTestBase+dashboardValid), LoadOptions{})
		if err != nil {
			t.Fatalf("expected valid dashboard config, got: %v", err)
		}
		if cfg.Dashboard.SessionTTL.Duration != 12*time.Hour {
			t.Fatalf("expected default session_ttl 12h, got %s", cfg.Dashboard.SessionTTL.Duration)
		}
	})

	t.Run("loopback http base_url is allowed", func(t *testing.T) {
		yamlStr := dashboardTestBase + strings.Replace(dashboardValid, "https://marv.example.com", "http://127.0.0.1:9090", 1)
		if _, err := Load([]byte(yamlStr), LoadOptions{}); err != nil {
			t.Fatalf("expected a loopback http base_url to validate, got: %v", err)
		}
	})

	t.Run("orgs alone satisfy the allow-list", func(t *testing.T) {
		yamlStr := dashboardTestBase + strings.Replace(dashboardValid, "  allowed_users:\n    - mwp\n", "  allowed_orgs:\n    - my-org\n", 1)
		if _, err := Load([]byte(yamlStr), LoadOptions{}); err != nil {
			t.Fatalf("expected dashboard.allowed_orgs to satisfy the allow-list, got: %v", err)
		}
	})

	t.Run("enabled without allow-list fails closed", func(t *testing.T) {
		yamlStr := dashboardTestBase + strings.Replace(dashboardValid, "  allowed_users:\n    - mwp\n", "", 1)
		if _, err := Load([]byte(yamlStr), LoadOptions{}); err == nil ||
			!strings.Contains(err.Error(), "allowed_users or dashboard.allowed_orgs") {
			t.Fatalf("expected allow-list requirement error, got: %v", err)
		}
	})

	cases := []struct {
		name    string
		mutate  string
		wantErr string
	}{
		{"missing client_id", "", "client_id"},
		{"missing client_secret", "", "client_secret"},
		{"missing session_secret", "", "session_secret"},
		{"missing base_url", "", "dashboard.base_url"},
		{"session_secret not base64", "Zm9vLXRlc3Rpbmctb25seS1yYW5kb20tMzIh!!", "session_secret"},
		{"session_secret too short", "c2hvcnQ=", "session_secret"},
		{"bad base_url", "not-a-url", "dashboard.base_url"},
		{"base_url with a path", "https://marv.example.com/dashboard", "origin without a path"},
		{"base_url with a query", "https://marv.example.com/?next=/x", "origin without a query"},
		{"plaintext base_url off-loopback", "http://marv.example.com", "uses http:// for a non-loopback host"},
		{"empty allowed user", "", "allowed_users"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			block := dashboardValid
			switch tc.name {
			case "missing client_id":
				block = strings.Replace(block, "    client_id: client-1\n", "", 1)
			case "missing client_secret":
				block = strings.Replace(block, "    client_secret: shhh\n", "", 1)
			case "missing session_secret":
				block = strings.Replace(block, "  session_secret: "+dashSessionSecret+"\n", "", 1)
			case "missing base_url":
				block = strings.Replace(block, "  base_url: https://marv.example.com\n", "", 1)
			case "empty allowed user":
				block = strings.Replace(block, "    - mwp\n", "    - \" \"\n", 1)
			default:
				if tc.name == "session_secret not base64" || tc.name == "session_secret too short" {
					block = strings.Replace(block, dashSessionSecret, tc.mutate, 1)
				} else {
					block = strings.Replace(block, "https://marv.example.com", tc.mutate, 1)
				}
			}
			if _, err := Load([]byte(dashboardTestBase+block), LoadOptions{}); err == nil ||
				!strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}

	t.Run("disabled dashboard needs no credentials", func(t *testing.T) {
		yamlStr := dashboardTestBase + `dashboard:
  enabled: false
`
		if _, err := Load([]byte(yamlStr), LoadOptions{}); err != nil {
			t.Fatalf("expected disabled dashboard to validate, got: %v", err)
		}
	})

	t.Run("session_ttl bounds enforced", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			ttl     string
			wantErr string
		}{
			{"negative ttl rejected", "-1h", "session_ttl"},
			{"sub-second ttl rejected", "500ms", "session_ttl"},
			{"over 7d rejected", "169h", "session_ttl"},
			{"multi-year ttl rejected", "87600h", "session_ttl"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				block := dashboardValid + "  session_ttl: " + tc.ttl + "\n"
				if _, err := Load([]byte(dashboardTestBase+block), LoadOptions{}); err == nil ||
					!strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q for session_ttl=%s, got: %v", tc.wantErr, tc.ttl, err)
				}
			})
		}

		for _, ttl := range []string{"1s", "12h", "168h"} {
			block := dashboardValid + "  session_ttl: " + ttl + "\n"
			if _, err := Load([]byte(dashboardTestBase+block), LoadOptions{}); err != nil {
				t.Fatalf("expected session_ttl=%s to validate, got: %v", ttl, err)
			}
		}

		// Explicit invalid session_ttl is rejected even when disabled.
		disabledBadTTL := dashboardTestBase + "dashboard:\n  enabled: false\n  session_ttl: -5s\n"
		if _, err := Load([]byte(disabledBadTTL), LoadOptions{}); err == nil ||
			!strings.Contains(err.Error(), "session_ttl") {
			t.Fatalf("expected invalid session_ttl rejected even when disabled, got: %v", err)
		}
	})

	t.Run("AllowMissingEnv accepts env placeholder secret while rejecting literal bad secrets", func(t *testing.T) {
		envBlock := strings.Replace(dashboardValid, dashSessionSecret, "${env.MARV_DASHBOARD_SESSION_SECRET}", 1)
		cfg, err := Load([]byte(dashboardTestBase+envBlock), LoadOptions{
			AllowMissingEnv: true,
			LookupEnv:       func(string) (string, bool) { return "", false },
		})
		if err != nil {
			t.Fatalf("expected ${env.MARV_DASHBOARD_SESSION_SECRET} to pass with AllowMissingEnv=true, got: %v", err)
		}
		if !cfg.HasPlaceholderEnv {
			t.Fatalf("expected HasPlaceholderEnv=true")
		}

		// Literal placeholder string without AllowMissingEnv must still fail!
		literalPlaceholder := strings.Replace(dashboardValid, dashSessionSecret, "placeholder-MARV_DASHBOARD_SESSION_SECRET", 1)
		if _, err := Load([]byte(dashboardTestBase+literalPlaceholder), LoadOptions{}); err == nil ||
			!strings.Contains(err.Error(), "session_secret") {
			t.Fatalf("expected literal placeholder- string to be rejected when AllowMissingEnv=false, got: %v", err)
		}

		// Hardcoded bad secret must STILL fail even when AllowMissingEnv=true and another env var triggered HasPlaceholderEnv!
		badWithOtherPlaceholder := strings.Replace(dashboardValid, dashSessionSecret, "not-valid-base64!!!", 1)
		badWithOtherPlaceholder = strings.Replace(badWithOtherPlaceholder, "client-1", "${env.MARV_GITHUB_CLIENT_ID}", 1)
		if _, err := Load([]byte(dashboardTestBase+badWithOtherPlaceholder), LoadOptions{
			AllowMissingEnv: true,
			LookupEnv:       func(string) (string, bool) { return "", false },
		}); err == nil || !strings.Contains(err.Error(), "session_secret") {
			t.Fatalf("expected non-placeholder bad session_secret to fail even with AllowMissingEnv=true, got: %v", err)
		}
	})
}

func TestInvalidFixturesRejected(t *testing.T) {
	cases := []struct {
		file    string
		wantErr string
	}{
		{file: "invalid-cycle-direct.yaml", wantErr: "routing cycle detected"},
		{file: "invalid-weights-sum.yaml", wantErr: "weights must sum to 100"},
		{file: "invalid-nonlocal-local-fallback.yaml", wantErr: "local=false"},
		{file: "invalid-nesting-depth.yaml", wantErr: "max_nesting_depth"},
		{file: "invalid-missing-catchall.yaml", wantErr: "catch_all"},
		{file: "invalid-simple-as-target.yaml", wantErr: "simple virtual model"},
		{file: "invalid-unknown-field.yaml", wantErr: "force_local_onyl"},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			path := filepath.Join("..", "..", "configs", "testdata", tc.file)
			_, err := LoadFile(path, LoadOptions{AllowMissingEnv: true})
			if err == nil {
				t.Fatalf("expected error containing %q for %s, got nil", tc.wantErr, tc.file)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q for %s, got: %v", tc.wantErr, tc.file, err)
			}
		})
	}
}

func TestMissingAndEmptyEnvRejected(t *testing.T) {
	raw := `
version: 2
providers:
  openai:
    endpoint:
      dialects: [openai]
    keys: ["${env.OPENAI_KEY}"]
virtual_keys:
  k1: { name: test, key: "${env.VK_KEY}" }
`
	// Missing env var fails.
	_, err := Load([]byte(raw), LoadOptions{
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err == nil || !strings.Contains(err.Error(), "missing or empty") {
		t.Fatalf("expected missing env error, got: %v", err)
	}

	// Present-but-empty env var ALSO fails (cannot silently turn provider keyless or disable admin auth).
	_, err = Load([]byte(raw), LoadOptions{
		LookupEnv: func(k string) (string, bool) {
			if k == "OPENAI_KEY" {
				return "", true
			}
			return "vk-secret", true
		},
	})
	if err == nil || !strings.Contains(err.Error(), "OPENAI_KEY") {
		t.Fatalf("expected empty env var error for OPENAI_KEY, got: %v", err)
	}
}

func TestSecurityValidationGuards(t *testing.T) {
	t.Run("no virtual_keys requires allow_anonymous", func(t *testing.T) {
		raw := `
version: 2
providers:
  local:
    endpoint:
      engine: llamacpp
      base_url: http://127.0.0.1:8081
    local: true
`
		if _, err := Load([]byte(raw), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "allow_anonymous") {
			t.Fatalf("expected allow_anonymous error, got: %v", err)
		}
		rawOptIn := raw + "server:\n  allow_anonymous: true\n"
		if _, err := Load([]byte(rawOptIn), LoadOptions{}); err != nil {
			t.Fatalf("expected allow_anonymous opt-in to validate, got: %v", err)
		}
	})

	t.Run("non-loopback admin_listen requires admin_key", func(t *testing.T) {
		raw := `
version: 2
server:
  admin_listen: ":9090"
  allow_anonymous: true
providers:
  local:
    endpoint:
      engine: llamacpp
      base_url: http://127.0.0.1:8081
    local: true
`
		if _, err := Load([]byte(raw), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "admin_key") {
			t.Fatalf("expected admin_key required for :9090, got: %v", err)
		}
		rawWithKey := strings.Replace(raw, `admin_listen: ":9090"`, "admin_listen: \":9090\"\n  admin_key: \"super-secret\"", 1)
		if _, err := Load([]byte(rawWithKey), LoadOptions{}); err != nil {
			t.Fatalf("expected :9090 with admin_key to validate, got: %v", err)
		}
	})

	t.Run("custom provider requires base_url and normalizes trailing /v1", func(t *testing.T) {
		rawNoURL := `
version: 2
server:
  allow_anonymous: true
providers:
  custom:
    endpoint:
      dialects: [openai]
`
		if _, err := Load([]byte(rawNoURL), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "base_url is required") {
			t.Fatalf("expected missing base_url error, got: %v", err)
		}

		rawWithV1 := rawNoURL + "      base_url: https://api.example.com/v1/\n"
		cfg, err := Load([]byte(rawWithV1), LoadOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := cfg.Providers["custom"].Endpoint.BaseURL; got != "https://api.example.com" {
			t.Fatalf("expected normalized base_url https://api.example.com, got %q", got)
		}
	})

	t.Run("scope empty list matches no keys and key named all is rejected", func(t *testing.T) {
		raw := `
version: 2
providers:
  local:
    endpoint:
      engine: llamacpp
      base_url: http://127.0.0.1:8081
    local: true
virtual_keys:
  k1: { name: k1, key: s1 }
routing:
  rules:
    - name: r-empty
      scope: []
      when: 'model == "x"'
      target: local/m1
    - name: r-omitted
      when: 'model == "y"'
      target: local/m1
`
		cfg, err := Load([]byte(raw), LoadOptions{})
		if err != nil {
			t.Fatalf("load scope test: %v", err)
		}
		if cfg.Routing.Rules[0].Scope.Matches("k1") {
			t.Fatalf("expected explicit empty scope: [] to match no keys")
		}
		if !cfg.Routing.Rules[1].Scope.Matches("k1") {
			t.Fatalf("expected omitted scope to default to matching all keys")
		}
		// Verify Clone() preserves unexported Scope.explicit as well as All/Keys!
		cloned := cfg.Clone()
		if !cloned.Routing.Rules[0].Scope.explicit || cloned.Routing.Rules[0].Scope.Matches("k1") {
			t.Fatalf("Clone() must preserve Scope.explicit and empty-scope semantics")
		}
		if cloned.Routing.Rules[1].Scope.explicit || !cloned.Routing.Rules[1].Scope.Matches("k1") {
			t.Fatalf("Clone() must preserve omitted-scope defaults")
		}

		rawReserved := strings.Replace(raw, "k1: { name: k1, key: s1 }", "all: { name: all, key: s1 }", 1)
		if _, err := Load([]byte(rawReserved), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected virtual key ID 'all' to be rejected, got: %v", err)
		}
	})
}

func TestParseModelRefAndModifiers(t *testing.T) {
	ref, err := ParseModelRef("openrouter/qwen/qwen3.8-27b")
	if err != nil || ref.Provider != "openrouter" || ref.Model != "qwen/qwen3.8-27b" {
		t.Fatalf("unexpected ref: %+v err=%v", ref, err)
	}
	ref2, err := ParseModelRef("llamacpp[iapetus]/ternary-bonsai-2.5-27b")
	if err != nil || ref2.Provider != "llamacpp[iapetus]" || ref2.Model != "ternary-bonsai-2.5-27b" {
		t.Fatalf("unexpected ref2: %+v err=%v", ref2, err)
	}

	cases := []struct {
		raw          string
		wantBase     string
		wantLocal    bool
		wantHasColon bool
		wantSuffix   string
	}{
		{"virtual/coder:local-only", "virtual/coder", true, false, ""},
		{"ollama/llama3.1:8b-instruct", "ollama/llama3.1:8b-instruct", false, true, ":8b-instruct"},
		{"ollama/llama3.1:8b:local-only", "ollama/llama3.1:8b", true, true, ":8b"},
		{"virtual/coder:local-onyl", "virtual/coder:local-onyl", false, true, ":local-onyl"},
		{"virtual/coder:lcoal-only", "virtual/coder:lcoal-only", false, true, ":lcoal-only"},
		{"virtual/coder:local-only:", "virtual/coder:local-only:", false, true, ":"},
		{"prov/model:local", "prov/model:local", false, true, ":local"},
		{"plain-model", "plain-model", false, false, ""},
	}
	for _, tc := range cases {
		base, localOnly, err := ParseRequestedModel(tc.raw)
		if err != nil {
			t.Fatalf("ParseRequestedModel(%q) unexpected error: %v", tc.raw, err)
		}
		if base != tc.wantBase || localOnly != tc.wantLocal {
			t.Fatalf("ParseRequestedModel(%q) = (%q, %v), want (%q, %v)", tc.raw, base, localOnly, tc.wantBase, tc.wantLocal)
		}
		suffix, hasColon := HasTrailingColonSuffix(base)
		if hasColon != tc.wantHasColon || suffix != tc.wantSuffix {
			t.Fatalf("HasTrailingColonSuffix(%q) = (%q, %v), want (%q, %v)", base, suffix, hasColon, tc.wantSuffix, tc.wantHasColon)
		}
	}
}

func TestConfigCloneDeepCopyReflection(t *testing.T) {
	var populate func(v reflect.Value, depth int)
	populate = func(v reflect.Value, depth int) {
		// Deep enough to reach the elements of Capabilities.HostedTools (a slice
		// behind a pointer, seven levels down), so no populated slice is left nil.
		if depth > 8 {
			return
		}
		if v.Type() == reflect.TypeOf(Duration{}) {
			v.Set(reflect.ValueOf(Duration{Duration: 42 * time.Second}))
			return
		}
		if v.Type() == reflect.TypeOf(Scope{}) {
			v.Set(reflect.ValueOf(Scope{All: false, Keys: []string{"k1", "k2"}, explicit: true}))
			return
		}
		switch v.Kind() {
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Int, reflect.Int64:
			v.SetInt(7)
		case reflect.Float64:
			v.SetFloat(0.75)
		case reflect.String:
			v.SetString("val")
		case reflect.Ptr:
			elem := reflect.New(v.Type().Elem())
			populate(elem.Elem(), depth+1)
			v.Set(elem)
		case reflect.Slice:
			sl := reflect.MakeSlice(v.Type(), 1, 1)
			populate(sl.Index(0), depth+1)
			v.Set(sl)
		case reflect.Map:
			m := reflect.MakeMap(v.Type())
			k := reflect.New(v.Type().Key()).Elem()
			populate(k, depth+1)
			val := reflect.New(v.Type().Elem()).Elem()
			populate(val, depth+1)
			m.SetMapIndex(k, val)
			v.Set(m)
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				f := v.Field(i)
				if f.CanSet() {
					populate(f, depth+1)
				}
			}
		}
	}

	orig := &Config{}
	populate(reflect.ValueOf(orig).Elem(), 0)
	cloned := orig.Clone()

	if !reflect.DeepEqual(orig, cloned) {
		t.Fatalf("cloned Config is not DeepEqual to original")
	}

	var assertNoSharedRefs func(path string, a, b reflect.Value)
	assertNoSharedRefs = func(path string, a, b reflect.Value) {
		switch a.Kind() {
		case reflect.Ptr:
			if a.IsNil() || b.IsNil() {
				return
			}
			if a.Pointer() == b.Pointer() {
				t.Errorf("shared pointer at %s (%#x)", path, a.Pointer())
				return
			}
			assertNoSharedRefs(path+"*", a.Elem(), b.Elem())
		case reflect.Slice:
			if a.Len() == 0 || b.Len() == 0 {
				return
			}
			if a.Pointer() == b.Pointer() {
				t.Errorf("shared slice backing array at %s (%#x)", path, a.Pointer())
				return
			}
			for i := 0; i < a.Len(); i++ {
				assertNoSharedRefs(path+"[]", a.Index(i), b.Index(i))
			}
		case reflect.Map:
			if a.IsNil() || b.IsNil() {
				return
			}
			if a.Pointer() == b.Pointer() {
				t.Errorf("shared map at %s (%#x)", path, a.Pointer())
				return
			}
			iter := a.MapRange()
			for iter.Next() {
				k := iter.Key()
				assertNoSharedRefs(path+"[k]", iter.Value(), b.MapIndex(k))
			}
		case reflect.Struct:
			for i := 0; i < a.NumField(); i++ {
				sf := a.Type().Field(i)
				assertNoSharedRefs(path+"."+sf.Name, a.Field(i), b.Field(i))
			}
		}
	}
	assertNoSharedRefs("Config", reflect.ValueOf(orig), reflect.ValueOf(cloned))
}

func TestTTFTPer1kTokensDefaultAndOverride(t *testing.T) {
	base := "version: 2\nserver:\n  allow_anonymous: true\n%s\nproviders:\n  p:\n    endpoint:\n      base_url: http://127.0.0.1:1\n"
	def, err := Load([]byte(fmt.Sprintf(base, "")), LoadOptions{})
	if err != nil {
		t.Fatalf("load default: %v", err)
	}
	if got := def.Server.Timeouts.TTFTPer1kTokens.Duration; got != 500*time.Millisecond {
		t.Fatalf("expected default ttft_per_1k_tokens 500ms, got %s", got)
	}
	set, err := Load([]byte(fmt.Sprintf(base, "  timeouts:\n    ttft_per_1k_tokens: 2s")), LoadOptions{})
	if err != nil {
		t.Fatalf("load override: %v", err)
	}
	if got := set.Server.Timeouts.TTFTPer1kTokens.Duration; got != 2*time.Second {
		t.Fatalf("expected ttft_per_1k_tokens 2s, got %s", got)
	}
}

func TestProviderNativeDialects(t *testing.T) {
	load := func(providerYAML string) (*Config, error) {
		return Load([]byte("version: 2\nserver:\n  allow_anonymous: true\nproviders:\n  p:\n    endpoint:\n      base_url: http://127.0.0.1:1\n"+providerYAML), LoadOptions{})
	}

	// Default: a provider speaks only its primary dialect.
	cfg, err := load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p := cfg.Providers["p"]
	if p.PrimaryDialect() != "openai" || !p.Speaks("openai") || p.Speaks("anthropic") || !reflect.DeepEqual(p.Endpoint.Dialects, []string{"openai"}) {
		t.Fatalf("expected openai-only default, got primary=%q dialects=%v", p.PrimaryDialect(), p.Endpoint.Dialects)
	}

	// dialects sets the primary to its first entry; per-dialect base URL override applies.
	cfg, err = load("      engine: llamacpp\n      dialects: [openai, anthropic]\n      dialect_base_urls:\n        anthropic: http://127.0.0.1:2/anthropic\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p = cfg.Providers["p"]
	if p.PrimaryDialect() != "openai" || !p.Speaks("openai") || !p.Speaks("anthropic") {
		t.Fatalf("expected primary openai speaking both, got primary=%q dialects=%v", p.PrimaryDialect(), p.Endpoint.Dialects)
	}
	if got := p.BaseURLFor("anthropic"); got != "http://127.0.0.1:2/anthropic" {
		t.Fatalf("expected anthropic base URL override, got %q", got)
	}
	if got := p.BaseURLFor("openai"); got != "http://127.0.0.1:1" {
		t.Fatalf("expected openai to use base_url, got %q", got)
	}

	for name, y := range map[string]string{
		"empty dialects":           "      dialects: []\n",
		"removed scalar dialect":   "      dialect: openai\n",
		"unknown dialect":          "      dialects: [openai, gemini]\n",
		"duplicate dialect":        "      dialects: [openai, openai]\n",
		"base url for unlisted":    "      dialects: [openai]\n      dialect_base_urls:\n        anthropic: http://127.0.0.1:2\n",
		"invalid dialect base url": "      dialects: [openai, anthropic]\n      dialect_base_urls:\n        anthropic: not-a-url\n",
	} {
		if _, err := load(y); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
	if _, err := load("      dialects: []\n"); err == nil || !strings.Contains(err.Error(), "dialects must not be empty") {
		t.Errorf("explicit empty dialects: expected 'dialects must not be empty', got %v", err)
	}
}

func TestProviderDialectDeclarationsAreNormalizedAndGuarded(t *testing.T) {
	load := func(providerYAML string) (*Config, error) {
		return Load([]byte("version: 2\nserver:\n  allow_anonymous: true\nproviders:\n  p:\n    endpoint:\n      base_url: http://yoshi.lab:8000\n"+providerYAML), LoadOptions{})
	}
	const both = "      dialects: [openai, anthropic]\n"

	// Per-dialect URLs get the same normalisation as base_url, so appending "/v1/..." can
	// never yield "//v1/" or "/v1/v1/"; dialect names are trimmed and lower-cased.
	for raw, want := range map[string]string{
		"http://yoshi.lab:9000/anth/":     "http://yoshi.lab:9000/anth",
		"http://yoshi.lab:9000/anth/v1":   "http://yoshi.lab:9000/anth",
		"http://yoshi.lab:9000/anth/v1/":  "http://yoshi.lab:9000/anth",
		"'  http://yoshi.lab:9000/anth '": "http://yoshi.lab:9000/anth",
	} {
		cfg, err := load("      dialects: [OpenAI, 'anthropic ']\n      dialect_base_urls:\n        Anthropic: " + raw + "\n")
		if err != nil {
			t.Fatalf("%s: load: %v", raw, err)
		}
		p := cfg.Providers["p"]
		if got := p.BaseURLFor("anthropic"); got != want {
			t.Errorf("%s: BaseURLFor(anthropic) = %q, want %q", raw, got, want)
		}
		if !reflect.DeepEqual(p.Endpoint.Dialects, []string{"openai", "anthropic"}) || p.PrimaryDialect() != "openai" {
			t.Errorf("%s: dialects not canonicalised: primary=%q dialects=%v", raw, p.PrimaryDialect(), p.Endpoint.Dialects)
		}
	}

	accept := map[string]string{
		"local, other port on the same host":      both + "      dialect_base_urls:\n        anthropic: http://yoshi.lab:8095\n    local: true\n",
		"local, same host in a different case":    both + "      dialect_base_urls:\n        anthropic: http://YOSHI.Lab:8095\n    local: true\n",
		"local, other host with explicit opt-out": both + "      dialect_base_urls_allow_remote: true\n      dialect_base_urls:\n        anthropic: https://gateway.example.com\n    local: true\n",
		"non-local, other host":                   both + "      dialect_base_urls:\n        anthropic: https://gateway.example.com\n",
		"explicit auth style":                     both + "      dialect_auth:\n        Anthropic: Bearer\n",
	}
	for name, y := range accept {
		if _, err := load(y); err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
	}

	reject := map[string]string{
		"override of the primary dialect":  both + "      dialect_base_urls:\n        openai: http://yoshi.lab:9000\n",
		"local, other host":                both + "      dialect_base_urls:\n        anthropic: https://gateway.example.com\n    local: true\n",
		"local, other scheme on same host": both + "      dialect_base_urls:\n        anthropic: https://yoshi.lab:8000\n    local: true\n",
		"empty dialect base url":           both + "      dialect_base_urls:\n        anthropic: ''\n",
		"unknown auth style":               both + "      dialect_auth:\n        anthropic: basic\n",
		"auth style for unlisted dialect":  "      dialects: [openai]\n      dialect_auth:\n        anthropic: both\n",
	}
	for name, y := range reject {
		if _, err := load(y); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}

	// Inferred auth styles, and an explicit override.
	for _, tc := range []struct{ yaml, dialect, want string }{
		{both, "openai", AuthStyleBearer},
		{both, "anthropic", AuthStyleBoth},
		{"      dialects: [anthropic, openai]\n", "anthropic", AuthStyleXAPIKey},
		{"      dialects: [anthropic, openai]\n", "openai", AuthStyleBearer},
		{both + "      dialect_auth:\n        anthropic: x-api-key\n", "anthropic", AuthStyleXAPIKey},
	} {
		cfg, err := load(tc.yaml)
		if err != nil {
			t.Fatalf("load %q: %v", tc.yaml, err)
		}
		if got := cfg.Providers["p"].AuthStyleFor(tc.dialect); got != tc.want {
			t.Errorf("AuthStyleFor(%s) with %q = %q, want %q", tc.dialect, tc.yaml, got, tc.want)
		}
	}

	// The declared list is the only source of truth: a provider built without one speaks
	// nothing, and Validate refuses it.
	bare := &ProviderConfig{Endpoint: ProviderEndpoint{BaseURL: "http://yoshi.lab:8000"}}
	if bare.Speaks("openai") || bare.PrimaryDialect() != "" {
		t.Errorf("a provider with an empty dialects list must not speak any dialect")
	}
	cfg, err := load(both)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.Providers["p"].Endpoint.Dialects = nil
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "dialects must not be empty") {
		t.Errorf("expected Validate to reject an empty dialects list, got %v", err)
	}
}

func TestRejectsUnsupportedConfigVersion(t *testing.T) {
	raw := `version: 1
server:
  allow_anonymous: true
providers:
  p:
    endpoint:
      base_url: http://127.0.0.1:8000
`
	_, err := Load([]byte(raw), LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "unsupported config version 1 (expected 2)") {
		t.Fatalf("expected unsupported config version 1 error, got: %v", err)
	}
}
