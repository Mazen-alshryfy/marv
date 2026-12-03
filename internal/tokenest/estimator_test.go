package tokenest

import (
	"strings"
	"testing"
)

func TestInspectBodyMultimodalAndTools(t *testing.T) {
	est := New()
	body := []byte(`{
		"model": "virtual/coder",
		"stream": true,
		"max_tokens": 1024,
		"tools": [{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}],
		"response_format": {"type":"json_schema","json_schema":{"name":"out"}},
		"messages": [
			{"role":"user","content":[
				{"type":"text","text":"What is in this screenshot?"},
				{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}
			]}
		]
	}`)

	ins, err := est.InspectBody(body)
	if err != nil {
		t.Fatalf("InspectBody: %v", err)
	}
	if ins.Model != "virtual/coder" || !ins.Stream {
		t.Fatalf("unexpected model/stream: %+v", ins)
	}
	if !ins.Capabilities.HasImages || !ins.Capabilities.HasTools || !ins.Capabilities.HasStructuredOutput {
		t.Fatalf("expected images+tools+structured_output detected, got %+v", ins.Capabilities)
	}
	if ins.Capabilities.EstimatedInputTokens < defaultImageTokenBudget {
		t.Fatalf("expected image token budget included, got %d", ins.Capabilities.EstimatedInputTokens)
	}
	if ins.Capabilities.RequestedMaxOutput != 1024 {
		t.Fatalf("expected max_output=1024, got %d", ins.Capabilities.RequestedMaxOutput)
	}
	// Excerpt must NOT contain raw base64 image data, and MUST carry metadata marker.
	if strings.Contains(ins.ClassifierExcerpt, "AAAA") || !strings.Contains(ins.ClassifierExcerpt, "images=1") {
		t.Fatalf("unexpected classifier excerpt: %q", ins.ClassifierExcerpt)
	}
}
