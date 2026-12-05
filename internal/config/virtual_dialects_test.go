package config

import (
	"reflect"
	"strings"
	"testing"
)

const dialectsTestProviders = `
version: 2
server:
  allow_anonymous: true
providers:
  ts:
    endpoint:
      dialects: [typesafe]
      base_url: http://ts.test
    passthrough: ["jev-latest", "jev-preview"]
  oai:
    endpoint:
      base_url: http://oai.test
    passthrough: ["m"]
  anth:
    endpoint:
      dialects: [anthropic]
      base_url: http://anth.test
    passthrough: ["m"]
`

func complexVM(extra, target string) string {
	return `
        type: complex` + extra + `
        classifier:
          target: ts/jev-latest
        catch_all:
          target: ` + target + `
        classes:
          - name: a
            signals: ["s"]
            examples: ["e"]
            route:
              target: ` + target + `
          - name: b
            signals: ["s"]
            examples: ["e"]
            route:
              target: ` + target
}

// A virtual model serves what all its targets can serve (a chat target: everything; a
// TypeSafe target: typesafe only), never typesafe when it is complex, narrowed by what it
// or its provider declares. The classifier's dialect never counts.
func TestVirtualModelDialects(t *testing.T) {
	cfg, err := Load([]byte(dialectsTestProviders+`
virtual_providers:
  virtual:
    models:
      chat:
        type: simple
        route:
          target: oai/m
          fallbacks:
            - target: anth/m
              weight: 100
      answers:
        type: simple
        route:
          target: ts/jev-latest
          fallbacks:
            - target: ts/jev-preview
              weight: 100
      answers-with-chat-fallback:
        type: simple
        route:
          target: ts/jev-latest
          fallbacks:
            - target: oai/m
              weight: 100
      tagged:
        type: simple
        dialects: [TypeSafe]
        route:
          target: oai/m
      openai-only:
        type: simple
        dialects: [openai]
        route:
          target: anth/m
      reordered:
        type: simple
        dialects: [typesafe, anthropic, openai, anthropic]
        route:
          target: oai/m
      smart:`+complexVM("", "oai/m")+`
      outer:`+complexVM("", "virtual/smart")+`
      over-smart:
        type: simple
        route:
          target: oai/m
          fallbacks:
            - target: virtual/smart
              weight: 100
  answers-only:
    dialects: [typesafe]
    models:
      one:
        type: simple
        route:
          target: oai/m
  messages-only:
    dialects: [anthropic]
    models:
      inherits:
        type: simple
        route:
          target: oai/m
      overrides:
        type: simple
        dialects: [openai, anthropic]
        route:
          target: oai/m
`), LoadOptions{})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	chat := []string{"openai", "anthropic"}
	all := []string{"openai", "anthropic", "typesafe"}
	for id, want := range map[string][]string{
		"virtual/chat":                       all, // a /v1/systemone request is translated for a chat model
		"virtual/answers":                    {"typesafe"},
		"virtual/answers-with-chat-fallback": {"typesafe"}, // the chat fallback serves typesafe; the TypeSafe primary serves nothing else
		"virtual/tagged":                     {"typesafe"},
		"virtual/openai-only":                {"openai"},
		"virtual/reordered":                  all,
		"virtual/smart":                      chat, // complex: nothing to classify in a /v1/systemone request
		"virtual/outer":                      chat,
		"virtual/over-smart":                 chat, // limited by the complex model it falls back to
		"answers-only/one":                   {"typesafe"},
		"messages-only/inherits":             {"anthropic"},
		"messages-only/overrides":            chat,
		"virtual/nope":                       nil,
		"oai/m":                              nil,
		"not a ref":                          nil,
	} {
		if got := cfg.VirtualModelDialects(id); !reflect.DeepEqual(got, want) {
			t.Errorf("VirtualModelDialects(%q) = %v, want %v", id, got, want)
		}
	}
	for id, want := range map[string]bool{
		"virtual/tagged": true, "virtual/reordered": true, "answers-only/one": true,
		"virtual/chat": false, "virtual/answers": false, "messages-only/overrides": false, "virtual/nope": false,
	} {
		if got := cfg.VirtualModelDeclaresDialect(id, DialectTypeSafe); got != want {
			t.Errorf("VirtualModelDeclaresDialect(%q, typesafe) = %v, want %v", id, got, want)
		}
	}
	// The returned list is the caller's to keep: changing it does not change the next answer.
	cfg.VirtualModelDialects("virtual/chat")[0] = "x"
	if got := cfg.VirtualModelDialects("virtual/chat"); !reflect.DeepEqual(got, all) {
		t.Fatalf("a list was shared: %v", got)
	}
	// Clone copies the declarations.
	cp := cfg.Clone()
	cp.VirtualProviders["virtual"].Models["tagged"].Dialects[0] = "openai"
	cp.VirtualProviders["answers-only"].Dialects[0] = "openai"
	if cfg.VirtualProviders["virtual"].Models["tagged"].Dialects[0] != "TypeSafe" || cfg.VirtualProviders["answers-only"].Dialects[0] != "typesafe" {
		t.Fatalf("Clone shares the dialects slices")
	}
}

func TestVirtualModelDialectsValidation(t *testing.T) {
	simple := func(extra, routeBody string) string {
		return `
virtual_providers:
  virtual:
    models:
      vm:
        type: simple` + extra + `
        route:` + routeBody
	}
	const tsThenChat = `
          target: ts/jev-latest
          fallbacks:
            - target: oai/m
              weight: 100`
	for name, tc := range map[string]struct {
		yaml string
		want string // substring of the error; "" means the config must load
	}{
		"TypeSafe primary with a chat fallback": {simple("", tsThenChat), ""},
		"typesafe declared over chat targets":   {simple("\n        dialects: [typesafe]", "\n          target: oai/m"), ""},
		"every dialect over a chat target":      {simple("\n        dialects: [openai, anthropic, typesafe]", "\n          target: oai/m"), ""},
		"empty list":                            {simple("\n        dialects: []", "\n          target: ts/jev-latest"), `virtual model "virtual/vm": dialects: must not be empty`},
		"blank entry":                           {simple("\n        dialects: [\" \"]", "\n          target: oai/m"), `virtual model "virtual/vm": dialects: must not be empty`},
		"empty list on a provider": {`
virtual_providers:
  virtual:
    dialects: []
    models:
      vm:
        type: simple
        route:
          target: oai/m`, `virtual provider "virtual": dialects: must not be empty`},
		"chat declared over a TypeSafe target": {simple("\n        dialects: [openai, anthropic]", tsThenChat),
			`"virtual/vm" declares the openai dialect, but these targets cannot serve it: ts/jev-latest`},
		"typesafe and a chat dialect over a TypeSafe target": {simple("\n        dialects: [typesafe, anthropic]", "\n          target: ts/jev-latest"),
			`declares the anthropic dialect, but these targets cannot serve it: ts/jev-latest`},
		"unknown dialect": {simple("\n        dialects: [gemini]", "\n          target: oai/m"), `virtual model "virtual/vm": dialects: unknown dialect "gemini"`},
		"complex over TypeSafe targets": {`
virtual_providers:
  virtual:
    models:
      vm:` + complexVM("", "ts/jev-latest"), `a complex virtual model cannot use TypeSafe targets (ts/jev-latest)`},
		"complex declared typesafe by its provider": {`
virtual_providers:
  virtual:
    dialects: [typesafe]
    models:
      vm:` + complexVM("", "oai/m"), `a complex virtual model cannot serve the typesafe dialect`},
		"provider default typesafe over chat targets": {`
virtual_providers:
  virtual:
    dialects: [typesafe]
    models:
      vm:
        type: simple
        route:
          target: oai/m`, ""},
		"unknown dialect on a provider": {`
virtual_providers:
  virtual:
    dialects: [chat]
    models:
      vm:
        type: simple
        route:
          target: oai/m`, `virtual provider "virtual": dialects: unknown dialect "chat"`},
		"nested model serves less than its parent declares": {`
virtual_providers:
  virtual:
    models:
      inner:` + complexVM("\n        dialects: [openai]", "oai/m") + `
      vm:` + complexVM("\n        dialects: [openai, anthropic]", "virtual/inner"),
			`"virtual/vm" declares the anthropic dialect, but these targets cannot serve it: virtual/inner`},
		"nested model limits an undeclared parent": {`
virtual_providers:
  virtual:
    models:
      inner:` + complexVM("\n        dialects: [openai]", "oai/m") + `
      vm:` + complexVM("", "virtual/inner"), ""},
		"TypeSafe target next to a complex model": {`
virtual_providers:
  virtual:
    models:
      inner:` + complexVM("", "oai/m") + `
      vm:
        type: simple
        route:
          target: ts/jev-latest
          fallbacks:
            - target: virtual/inner
              weight: 100`, `"virtual/vm" serves no dialect: its TypeSafe targets (ts/jev-latest) answer only typesafe requests and its targets virtual/inner do not serve typesafe`},
		"local_fallback counts as a target": {simple("\n        dialects: [openai]", `
          target: oai/m
          local_fallback: tslocal/jev`), `declares the openai dialect, but these targets cannot serve it: tslocal/jev`},
	} {
		providers := dialectsTestProviders + `
  tslocal:
    local: true
    endpoint:
      dialects: [typesafe]
      base_url: http://tslocal.test
    passthrough: ["jev"]
`
		_, err := Load([]byte(providers+tc.yaml), LoadOptions{})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: want an error containing %q, got %v", name, tc.want, err)
		}
	}
}

// Routing rules can tell the endpoints apart.
func TestRoutingRulesSeeDialect(t *testing.T) {
	if _, err := Load([]byte(dialectsTestProviders+`
routing:
  rules:
    - name: answers
      scope: all
      when: 'dialect == "typesafe" && model == "default"'
      target: ts/jev-latest
`), LoadOptions{}); err != nil {
		t.Fatalf("a rule using `dialect` must compile: %v", err)
	}
}
