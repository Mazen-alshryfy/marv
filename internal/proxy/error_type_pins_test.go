package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/mwpastore/marv/internal/telemetry"
)

// errorTextSources are the files whose error messages can end up in DecisionRecord.Error
// or ClassifierError, and so are exported as error.type codes (telemetry.ErrorType /
// ClassifierErrorType map them by message prefix).
var errorTextSources = []string{
	"proxy.go",
	"responses.go",
	"../router/router.go",
	"../router/classifier.go",
	"../router/classifier_typesafe.go",
}

// errorTextPin is how one error message literal is classified: "proxy" (ErrorType),
// "classifier" (ClassifierErrorType) or "none" (never reaches a record, e.g. config
// compile errors), and the code it must map to.
type errorTextPin struct{ kind, code string }

// errorTextPins pins every plain error message in errorTextSources to its error.type code.
// Messages that wrap a sentinel ("%w: ...") are skipped: the sentinel leads the text and is
// pinned in TestOTLPErrorTypeKnowsProxyAndRouterSentinels. When this test fails because a
// message was added or reworded, classify it: add a prefix to the table in
// internal/telemetry/otlp.go if it deserves its own code, then pin it here.
var errorTextPins = map[string]errorTextPin{
	// proxy.go: the dispatch loop
	"cross-dialect translation (%s -> %s) unsupported for %s": {"proxy", "dialect_mismatch"},
	"failed to translate %s request to %s for %s: %w":         {"proxy", "translation_error"},
	"failed to translate %s response to %s: %w":               {"proxy", "translation_error"},
	"circuit breaker blocked %s: %s":                          {"proxy", "circuit_breaker_open"},
	"upstream HTTP %d: %s not served":                         {"proxy", "upstream_http_404"},
	"upstream HTTP %d":                                        {"proxy", "upstream_http_404"},
	"upstream HTTP %d: %s":                                    {"proxy", "upstream_http_404"},
	"upstream response read error: %v":                        {"proxy", "upstream_read_error"},
	"upstream response exceeded %d byte limit":                {"proxy", "upstream_response_too_large"},
	"pre-egress local-only invariant violation":               {"proxy", "local_only_violation"},
	"client disconnected":                                     {"proxy", "client_disconnected"},
	"client disconnected mid-stream":                          {"proxy", "client_disconnected"},
	"all upstream candidates failed":                          {"proxy", "upstream_failed"},
	// proxy.go: sentinels and stream reading
	"upstream SSE stream idle timeout exceeded":                       {"proxy", "stream_idle_timeout"},
	"upstream time-to-first-token timeout exceeded":                   {"proxy", "ttft_timeout"},
	"upstream context window exceeded":                                {"proxy", "context_overflow"},
	"upstream SSE stream closed before first data event":              {"proxy", "stream_error"},
	"upstream SSE exceeded pre-commit buffer before first data event": {"proxy", "stream_error"},
	"upstream reported the response as failed":                        {"proxy", "response_failed"},
	// proxy.go: rewriting the request's model field (a 400 before any attempt; no code of its own)
	"top-level model field not found":            {"proxy", "other"},
	"duplicate top-level JSON key":               {"proxy", "other"},
	"field %q is not a JSON string":              {"proxy", "other"},
	"expected JSON object":                       {"proxy", "other"},
	"unexpected trailing data after JSON object": {"proxy", "other"},
	"expected JSON object key string":            {"proxy", "other"},
	"expected ':' after object key":              {"proxy", "other"},
	"unexpected end of JSON object":              {"proxy", "other"},
	"expected ',' or '}' in JSON object":         {"proxy", "other"},
	"unterminated JSON object":                   {"proxy", "other"},
	"expected string start":                      {"proxy", "other"},
	"unterminated JSON string":                   {"proxy", "other"},
	"unexpected end of JSON value":               {"proxy", "other"},
	"unterminated JSON container":                {"proxy", "other"},
	"empty JSON primitive":                       {"proxy", "other"},
	// router.go
	"unknown virtual model type %q":                                         {"proxy", "config_error"},
	"classifier blocked %s: %s":                                             {"classifier", "classifier_circuit_open"},
	"compile allowed_models %q: %w":                                         {"none", ""},
	"compile rule %q: %w":                                                   {"none", ""},
	"program rule %q: %w":                                                   {"none", ""},
	"invalid or missing virtual key":                                        {"proxy", "unauthorized"},
	"model not allowed for virtual key":                                     {"proxy", "model_not_allowed"},
	"model not found":                                                       {"proxy", "model_not_found"},
	"no healthy/eligible upstream target available":                         {"proxy", "no_eligible_target"},
	"runtime routing loop or max nesting depth exceeded":                    {"proxy", "routing_loop"},
	"model does not satisfy request capabilities":                           {"proxy", "capability_mismatch"},
	"upstream provider dialect does not match endpoint dialect":             {"proxy", "dialect_mismatch"},
	"local-only privacy constraint prohibits routing to non-local provider": {"proxy", "local_only_violation"},
	// classifier.go
	"classifier target %s has no base_url":      {"classifier", "classifier_misconfigured"},
	"marshal classifier request: %w":            {"classifier", "classifier_internal"},
	"classifier request canceled: %w":           {"classifier", "classifier_canceled"},
	"classifier timeout: %w":                    {"classifier", "classifier_timeout"},
	"classifier request failed: %w":             {"classifier", "classifier_transport_error"},
	"read classifier response canceled: %w":     {"classifier", "classifier_canceled"},
	"read classifier response timeout: %w":      {"classifier", "classifier_timeout"},
	"read classifier response: %w":              {"classifier", "classifier_transport_error"},
	"classifier HTTP %d: %s":                    {"classifier", "classifier_http_404"},
	"decode anthropic classifier response: %w":  {"classifier", "classifier_bad_response"},
	"empty anthropic classifier response":       {"classifier", "classifier_bad_response"},
	"decode openai classifier response: %w":     {"classifier", "classifier_bad_response"},
	"empty openai classifier response":          {"classifier", "classifier_bad_response"},
	"classifier returned unrecognized class %q": {"classifier", "classifier_unrecognized_class"},
	// classifier_typesafe.go
	"decode typesafe classifier response: %w": {"classifier", "classifier_bad_response"},
	"empty typesafe classifier response":      {"classifier", "classifier_bad_response"},
}

var fmtVerb = regexp.MustCompile(`%[-+# 0]*[0-9]*(\.[0-9]+)?[a-zA-Z]`)

// renderErrorText fills a format string the way a call site would at run time: %d with an
// HTTP status (so "upstream HTTP %d" maps to its status code), anything else with text.
func renderErrorText(format string) string {
	return fmtVerb.ReplaceAllStringFunc(format, func(v string) string {
		if strings.HasSuffix(v, "d") {
			return "404"
		}
		return "detail"
	})
}

// errorTextLiterals returns every error message literal in file: the format of each
// fmt.Errorf / errors.New call, and each string literal or fmt.Sprintf format assigned to
// a .Error field.
func errorTextLiterals(t *testing.T, file string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	var out []string
	lit := func(e ast.Expr) {
		if bl, ok := e.(*ast.BasicLit); ok && bl.Kind == token.STRING {
			if s, err := strconv.Unquote(bl.Value); err == nil {
				out = append(out, s)
			}
		}
	}
	isCall := func(e ast.Expr, pkg, name string) (*ast.CallExpr, bool) {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return nil, false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return nil, false
		}
		id, ok := sel.X.(*ast.Ident)
		return call, ok && id.Name == pkg && len(call.Args) > 0
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if c, ok := isCall(n, "fmt", "Errorf"); ok {
				lit(c.Args[0])
			} else if c, ok := isCall(n, "errors", "New"); ok {
				lit(c.Args[0])
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Error" || i >= len(n.Rhs) {
					continue
				}
				if c, ok := isCall(n.Rhs[i], "fmt", "Sprintf"); ok {
					lit(c.Args[0])
				} else {
					lit(n.Rhs[i])
				}
			}
		}
		return true
	})
	return out
}

// ErrorType and ClassifierErrorType map free-form messages to codes by prefix. A reworded
// message would silently degrade to "other"; this walks the call sites so it fails instead.
func TestOTLPErrorTypePinsEveryErrorMessage(t *testing.T) {
	found := map[string]bool{}
	var unpinned []string
	for _, src := range errorTextSources {
		for _, msg := range errorTextLiterals(t, filepath.FromSlash(src)) {
			if strings.HasPrefix(msg, "%w") {
				continue // sentinel-led: pinned by the sentinel test
			}
			found[msg] = true
			pin, ok := errorTextPins[msg]
			if !ok {
				unpinned = append(unpinned, src+": "+strconv.Quote(msg))
				continue
			}
			rendered := renderErrorText(msg)
			var got string
			switch pin.kind {
			case "proxy":
				got = telemetry.ErrorType(rendered)
			case "classifier":
				got = telemetry.ClassifierErrorType(rendered)
			case "none":
				continue
			default:
				t.Fatalf("bad pin kind %q for %q", pin.kind, msg)
			}
			if got != pin.code {
				t.Errorf("%s: %q maps to error.type %q, pinned %q", src, msg, got, pin.code)
			}
		}
	}
	sort.Strings(unpinned)
	for _, u := range unpinned {
		t.Errorf("unpinned error message (classify it; see errorTextPins): %s", u)
	}
	for msg := range errorTextPins {
		if !found[msg] {
			t.Errorf("pinned error message no longer exists (reworded or removed?): %q", msg)
		}
	}
}
