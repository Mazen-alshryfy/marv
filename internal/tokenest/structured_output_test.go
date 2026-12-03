package tokenest

import "testing"

// TestInspectBodyStructuredOutputSignals covers every structured-output signal in both
// dialects, the deliberate non-signals, and malformed client-controlled values.
func TestInspectBodyStructuredOutputSignals(t *testing.T) {
	const msgs = `"messages":[{"role":"user","content":"hi"}]`
	const anthTool = `{"name":"get_weather","input_schema":{"type":"object"}}`
	const oaiTool = `{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}`

	cases := []struct {
		name string
		body string
		want bool
	}{
		// OpenAI Chat Completions.
		{"openai json_schema", `{"response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"},"strict":true}},` + msgs + `}`, true},
		{"openai json_object is JSON mode, not schema", `{"response_format":{"type":"json_object"},` + msgs + `}`, false},
		{"openai text", `{"response_format":{"type":"text"},` + msgs + `}`, false},
		{"openai json_object whose schema-ish payload mentions json_schema", `{"response_format":{"type":"json_object","note":"json_schema"},` + msgs + `}`, false},
		{"openai response_format bare string", `{"response_format":"json_schema",` + msgs + `}`, false},
		{"openai response_format type non-string", `{"response_format":{"type":["json_schema"]},` + msgs + `}`, false},
		{"openai strict function tool", `{"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"strict":true}}],` + msgs + `}`, true},
		{"openai non-strict function tool", `{"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"strict":false}}],` + msgs + `}`, false},
		{"openai strict among several tools", `{"tools":[` + oaiTool + `,{"type":"function","function":{"name":"g","strict":true}}],` + msgs + `}`, true},
		{"openai tool_choice required", `{"tools":[` + oaiTool + `],"tool_choice":"required",` + msgs + `}`, false},
		{"openai tool_choice named function", `{"tools":[` + oaiTool + `],"tool_choice":{"type":"function","function":{"name":"get_weather"}},` + msgs + `}`, false},
		{"openai function.strict string", `{"tools":[{"type":"function","function":{"name":"f","strict":"true"}}],` + msgs + `}`, false},
		{"openai function non-object", `{"tools":[{"type":"function","function":"f"}],` + msgs + `}`, false},

		// Anthropic Messages.
		{"anthropic output_config.format json_schema", `{"max_tokens":64,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},` + msgs + `}`, true},
		{"anthropic legacy output_format json_schema", `{"max_tokens":64,"output_format":{"type":"json_schema","schema":{"type":"object"}},` + msgs + `}`, true},
		{"anthropic output_config without format", `{"max_tokens":64,"output_config":{"effort":"low"},` + msgs + `}`, false},
		{"anthropic output_config.format other type", `{"max_tokens":64,"output_config":{"format":{"type":"text"}},` + msgs + `}`, false},
		{"anthropic output_config.format null", `{"max_tokens":64,"output_config":{"format":null},` + msgs + `}`, false},
		{"anthropic output_config non-object", `{"max_tokens":64,"output_config":"json_schema",` + msgs + `}`, false},
		{"anthropic output_config.format array", `{"max_tokens":64,"output_config":{"format":[{"type":"json_schema"}]},` + msgs + `}`, false},
		{"anthropic output_format null", `{"max_tokens":64,"output_format":null,` + msgs + `}`, false},
		{"anthropic strict tool", `{"max_tokens":64,"tools":[{"name":"f","strict":true,"input_schema":{"type":"object"}}],` + msgs + `}`, true},
		{"anthropic strict among several tools", `{"max_tokens":64,"tools":[` + anthTool + `,{"name":"g","strict":true,"input_schema":{"type":"object"}}],` + msgs + `}`, true},
		{"anthropic non-strict tool", `{"max_tokens":64,"tools":[{"name":"f","strict":false,"input_schema":{"type":"object"}}],` + msgs + `}`, false},
		{"anthropic tool strict non-bool", `{"max_tokens":64,"tools":[{"name":"f","strict":1,"input_schema":{"type":"object"}}],` + msgs + `}`, false},
		{"anthropic tool strict null", `{"max_tokens":64,"tools":[{"name":"f","strict":null,"input_schema":{"type":"object"}}],` + msgs + `}`, false},
		{"anthropic tool_choice tool", `{"max_tokens":64,"tools":[` + anthTool + `],"tool_choice":{"type":"tool","name":"get_weather"},` + msgs + `}`, false},
		{"anthropic tool_choice any", `{"max_tokens":64,"tools":[` + anthTool + `],"tool_choice":{"type":"any"},` + msgs + `}`, false},
		{"anthropic tools non-object entries", `{"max_tokens":64,"tools":["strict",true,null,42],` + msgs + `}`, false},
		{"tools not an array", `{"max_tokens":64,"tools":{"name":"f","strict":true},` + msgs + `}`, false},

		{"plain request", `{` + msgs + `}`, false},
	}
	est := New()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ins, err := est.InspectBody([]byte(tc.body))
			if err != nil {
				t.Fatalf("InspectBody: %v", err)
			}
			if got := ins.Capabilities.HasStructuredOutput; got != tc.want {
				t.Fatalf("HasStructuredOutput = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestInspectBodyForcedToolChoiceIsToolsOnly pins that forced tool use is reported as a
// tools need, not a structured-output need.
func TestInspectBodyForcedToolChoiceIsToolsOnly(t *testing.T) {
	body := `{"max_tokens":64,"tools":[{"name":"extract","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"extract"},"messages":[{"role":"user","content":"hi"}]}`
	ins, err := New().InspectBody([]byte(body))
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	if !ins.Capabilities.HasTools || ins.Capabilities.HasStructuredOutput {
		t.Fatalf("want HasTools only, got %+v", ins.Capabilities)
	}
}
