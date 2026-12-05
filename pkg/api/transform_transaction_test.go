package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/evanw/esbuild/internal/logger"
)

// These tests pin down the transactional behavior of Transform: a file is
// parsed and lowered into a private AST, and the generated output is committed
// only when the whole file is error-free and its source maps close. A failure
// late in the file (after earlier decorator/target/JSX rewrites) must never
// return half-rewritten code or a map referencing the original positions, and
// repeated or concurrent requests must not accumulate diagnostics or state.

const legacyExperimentalDecoratorsConfig = `{"compilerOptions":{"experimentalDecorators":true}}`

// canonicalLateFailure exercises the exact shape from the report: legacy
// TypeScript decorators are lowered for the early classes, and the file then
// fails with a recoverable syntax error on the final line.
const canonicalLateFailureSource = `function dec(target: any, key: string) {
  console.log(key);
}

export class EarlyDecorated {
  @dec
  value = 1;
}

export class LaterDecorated {
  @dec
  other = 2;
}

const broken = this is not valid TypeScript;
`

func transactionTestOptions(sourcefile string) TransformOptions {
	return TransformOptions{
		Loader:      LoaderTS,
		Sourcemap:   SourceMapInline,
		Sourcefile:  sourcefile,
		LogLevel:    LogLevelSilent,
		LogLimit:    0,
		TsconfigRaw: legacyExperimentalDecoratorsConfig,
	}
}

func decodeInlineSourceMap(t *testing.T, code []byte) map[string]interface{} {
	t.Helper()
	marker := []byte(inlineSourceMapPrefix)
	index := strings.Index(string(code), string(marker))
	if index < 0 {
		t.Fatal("expected an inline source map in the generated code")
	}
	payload := code[index+len(marker):]
	end := len(payload)
	if newline := strings.IndexByte(string(payload), '\n'); newline >= 0 && newline < end {
		end = newline
	}
	if commentEnd := strings.Index(string(payload[:end]), "*/"); commentEnd >= 0 {
		end = commentEnd
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(payload[:end])))
	if err != nil {
		t.Fatalf("invalid inline source map base64: %v", err)
	}
	var document map[string]interface{}
	if err := json.Unmarshal(decoded, &document); err != nil {
		t.Fatalf("invalid inline source map JSON: %v", err)
	}
	if version, _ := document["version"].(float64); version != 3 {
		t.Fatalf("expected source map version 3, got %v", document["version"])
	}
	return document
}

func TestTransformTransactionLateDecoratorFailureCommitsNothing(t *testing.T) {
	result := Transform(canonicalLateFailureSource, transactionTestOptions("transaction.ts"))

	if len(result.Errors) == 0 {
		t.Fatal("expected a diagnostic for the late syntax error")
	}
	if len(result.Code) != 0 {
		t.Fatalf("transaction leaked %d bytes of rewritten code despite errors", len(result.Code))
	}
	if len(result.Map) != 0 {
		t.Fatalf("transaction leaked %d bytes of source map despite errors", len(result.Map))
	}
	if len(result.LegalComments) != 0 {
		t.Fatalf("transaction leaked legal comments despite errors: %d bytes", len(result.LegalComments))
	}
	if result.MangleCache != nil {
		t.Fatal("mangle cache must not be returned for a failed transform")
	}

	// The recoverable syntax error must keep its first real location: the
	// offending "is" token on the final line, not a recovery position earlier
	// in the already-rewritten decorator section.
	markerIndex := strings.Index(canonicalLateFailureSource, "const broken")
	expectedLine := strings.Count(canonicalLateFailureSource[:markerIndex], "\n") + 1
	err := result.Errors[0]
	if err.Location == nil {
		t.Fatalf("expected a located diagnostic, got %q", err.Text)
	}
	if err.Location.Line != expectedLine {
		t.Fatalf("expected error on line %d, got line %d (%q)", expectedLine, err.Location.Line, err.Text)
	}
	if !strings.Contains(err.Location.LineText, "this is not valid TypeScript") {
		t.Fatalf("unexpected source line text: %q", err.Location.LineText)
	}
	// "const broken = " is 15 columns, then "this" occupies columns 15..18
	// and the reported token "is" starts at column 20 (0-based).
	if err.Location.Column != 20 || err.Location.Length != 2 {
		t.Fatalf("expected the real %q token at column 20 length 2, got column %d length %d",
			err.Text, err.Location.Column, err.Location.Length)
	}

	// The diagnostics must be ordered by their first real location and must
	// not contain the same report twice.
	seen := make(map[string]bool)
	for _, msg := range result.Errors {
		key := msg.Text
		if msg.Location != nil {
			key = fmt.Sprintf("%s|%d|%d|%d", msg.Text, msg.Location.Line, msg.Location.Column, msg.Location.Length)
		}
		if seen[key] {
			t.Fatalf("duplicate diagnostic reported: %q at %+v", msg.Text, msg.Location)
		}
		seen[key] = true
	}
}

func TestTransformTransactionLateTargetFailureCommitsNothing(t *testing.T) {
	// Early modern syntax is lowered successfully; the unsupported class
	// downgrade only fails on the last declaration.
	source := `const earlyValue = 1;
function earlyFunction() {
  return earlyValue;
}
class LateUnsupported {
  constructor() {
    this.x = 1;
  }
}
`
	opts := transactionTestOptions("target.ts")
	opts.TsconfigRaw = ""
	opts.Target = ES5

	result := Transform(source, opts)
	if len(result.Errors) == 0 {
		t.Fatal("expected the ES5 class downgrade to fail")
	}
	if len(result.Code) != 0 || len(result.Map) != 0 {
		t.Fatalf("failed target downgrade leaked output: code=%d map=%d", len(result.Code), len(result.Map))
	}
	var foundClassError bool
	for _, msg := range result.Errors {
		if strings.Contains(msg.Text, "Transforming class syntax") {
			foundClassError = true
			if msg.Location == nil || msg.Location.Line != 5 || msg.Location.Column != 0 {
				t.Fatalf("class error should point at the late class on line 5 col 0, got %+v", msg.Location)
			}
		}
	}
	if !foundClassError {
		t.Fatalf("expected a class-target diagnostic, got %v", result.Errors)
	}
}

func TestTransformTransactionLateDecoratorLoweringFailure(t *testing.T) {
	source := "function dec() {}\nclass Early { @dec x = 1; }\nclass Late { @dec #secret = 2; }\n"
	opts := transactionTestOptions("deco-private.ts")

	result := Transform(source, opts)
	if len(result.Errors) != 1 {
		t.Fatalf("expected exactly one diagnostic, got %d: %v", len(result.Errors), result.Errors)
	}
	if len(result.Code) != 0 || len(result.Map) != 0 {
		t.Fatalf("failed decorator lowering leaked output: code=%d map=%d", len(result.Code), len(result.Map))
	}
	err := result.Errors[0]
	if !strings.Contains(err.Text, "private identifiers") {
		t.Fatalf("expected the private-identifier decorator error, got %q", err.Text)
	}
	if err.Location == nil || err.Location.Line != 3 || err.Location.Column != 18 {
		t.Fatalf("expected the late private identifier at line 3 col 18, got %+v", err.Location)
	}
}

func TestTransformTransactionRepeatedAndConcurrentRequests(t *testing.T) {
	badOpts := transactionTestOptions("repeat.ts")
	goodSource := "export const answer: number = 42;\n"
	goodOpts := transactionTestOptions("repeat-good.ts")
	goodOpts.TsconfigRaw = ""

	// Alternate failing and successful requests on the same API surface. A
	// failure must not leave state that corrupts the next request, and the
	// failing request must report the same single diagnostic every time.
	var firstBadCount int
	for i := 0; i < 10; i++ {
		bad := Transform(canonicalLateFailureSource, badOpts)
		if len(bad.Errors) != 1 || len(bad.Code) != 0 || len(bad.Map) != 0 {
			t.Fatalf("iteration %d: bad transform wrong: errors=%d code=%d map=%d",
				i, len(bad.Errors), len(bad.Code), len(bad.Map))
		}
		if i == 0 {
			firstBadCount = len(bad.Errors)
		} else if len(bad.Errors) != firstBadCount || bad.Errors[0].Text != canonicalLateFailureErrorText() {
			t.Fatalf("iteration %d: diagnostics drifted: %v", i, bad.Errors)
		}

		good := Transform(goodSource, goodOpts)
		if len(good.Errors) != 0 {
			t.Fatalf("iteration %d: good transform after failure reported errors: %v", i, good.Errors)
		}
		if len(good.Code) == 0 || !inlineSourceMapsAreClosed(good.Code) {
			t.Fatalf("iteration %d: good transform did not commit closed output/map", i)
		}
	}

	// Concurrent requests (as the long-running service handles transform
	// requests on separate goroutines) must be isolated.
	var waitGroup sync.WaitGroup
	for i := 0; i < 16; i++ {
		waitGroup.Add(1)
		go func(i int) {
			defer waitGroup.Done()
			if i%2 == 0 {
				result := Transform(canonicalLateFailureSource, transactionTestOptions("concurrent-bad.ts"))
				if len(result.Code) != 0 || len(result.Map) != 0 || len(result.Errors) != 1 {
					t.Errorf("concurrent bad request %d wrong: errors=%d code=%d map=%d",
						i, len(result.Errors), len(result.Code), len(result.Map))
				}
			} else {
				result := Transform(goodSource, transactionTestOptions("concurrent-good.ts"))
				if len(result.Errors) != 0 || len(result.Code) == 0 {
					t.Errorf("concurrent good request %d failed: %v", i, result.Errors)
				}
			}
		}(i)
	}
	waitGroup.Wait()
}

func canonicalLateFailureErrorText() string {
	return `Expected ";" but found "is"`
}

func TestTransformTransactionCompatibleFamilies(t *testing.T) {
	cases := []struct {
		name     string
		source   string
		options  TransformOptions
		external bool
	}{
		{
			name:    "plain TypeScript",
			source:  "const x: number = 1;\nexport function f(a: string): string { return a.length + x; }\n",
			options: TransformOptions{Loader: LoaderTS, Sourcemap: SourceMapInline, Sourcefile: "plain.ts"},
		},
		{
			name:    "JSX/TSX",
			source:  "import React from 'react';\nconst App = () => <div className=\"x\"><span>hi</span></div>;\nexport default App;\n",
			options: TransformOptions{Loader: LoaderTSX, Sourcemap: SourceMapInline, Sourcefile: "app.tsx"},
		},
		{
			name:    "standard JavaScript decorators",
			source:  "function dec(value: any) { return value; }\nclass A { @dec x = 1; }\n",
			options: TransformOptions{Loader: LoaderTS, Sourcemap: SourceMapInline, Sourcefile: "standard-deco.ts"},
		},
		{
			name:   "legacy TypeScript decorators",
			source: "function dec(target: any, key: string) {}\nclass A {\n  @dec\n  x = 1;\n}\n",
			options: TransformOptions{
				Loader:      LoaderTS,
				Sourcemap:   SourceMapInline,
				Sourcefile:  "legacy-deco.ts",
				TsconfigRaw: legacyExperimentalDecoratorsConfig,
			},
		},
		{
			name:    "target downgrade",
			source:  "class A { x = 1; foo() { return this.x; } }\nconst arrow = () => 1;\nconst [a, b] = [1, 2];\n",
			options: TransformOptions{Loader: LoaderTS, Target: ES2015, Sourcemap: SourceMapInline, Sourcefile: "downgrade.ts"},
		},
		{
			name:     "external source map",
			source:   "const x: number = 1;\nexport { x };\n",
			options:  TransformOptions{Loader: LoaderTS, Sourcemap: SourceMapExternal, Sourcefile: "external.ts"},
			external: true,
		},
		{
			name:    "no source map",
			source:  "const x = 1;\n",
			options: TransformOptions{Loader: LoaderJS},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			test.options.LogLevel = LogLevelSilent
			result := Transform(test.source, test.options)
			if len(result.Errors) != 0 {
				t.Fatalf("successful family case reported errors: %v", result.Errors)
			}
			if len(result.Code) == 0 {
				t.Fatal("expected transformed code")
			}
			switch {
			case test.external:
				if !sourceMapDocumentIsClosed(result.Map) {
					t.Fatalf("external map was not closed/valid: %d bytes", len(result.Map))
				}
			case test.options.Sourcemap == SourceMapInline:
				if !inlineSourceMapsAreClosed(result.Code) {
					t.Fatal("inline source map was not closed/valid")
				}
				document := decodeInlineSourceMap(t, result.Code)
				if sources, _ := document["sources"].([]interface{}); len(sources) != 1 || sources[0] != test.options.Sourcefile {
					t.Fatalf("expected source %q in map, got %v", test.options.Sourcefile, document["sources"])
				}
			case test.options.Sourcemap == SourceMapNone:
				if strings.Contains(string(result.Code), "sourceMappingURL") {
					t.Fatal("did not expect a source map comment")
				}
			}
		})
	}
}

func TestTransformTransactionExistingSourceMapChain(t *testing.T) {
	// First transform produces mapped output (the "existing source map chain").
	original := "const answer: number = 42;\nexport function f(a: string): string { return a.length + answer; }\n"
	first := Transform(original, TransformOptions{
		Loader: LoaderTS, Sourcemap: SourceMapInline, Sourcefile: "orig.ts", LogLevel: LogLevelSilent,
	})
	if len(first.Errors) != 0 || len(first.Code) == 0 {
		t.Fatalf("first transform failed: %v", first.Errors)
	}
	firstMap := decodeInlineSourceMap(t, first.Code)
	if sources, _ := firstMap["sources"].([]interface{}); len(sources) != 1 || sources[0] != "orig.ts" {
		t.Fatalf("unexpected first map sources: %v", firstMap["sources"])
	}

	// Re-transform the mapped output. The inline map is an existing chain and
	// must be followed back to the original source, and the new map must close.
	second := Transform(string(first.Code), TransformOptions{
		Loader: LoaderJS, Sourcemap: SourceMapInline, Sourcefile: "middle.js", LogLevel: LogLevelSilent,
	})
	if len(second.Errors) != 0 {
		t.Fatalf("chained transform reported errors: %v", second.Errors)
	}
	if len(second.Code) == 0 || !inlineSourceMapsAreClosed(second.Code) {
		t.Fatal("chained transform did not commit closed output/map")
	}
	secondMap := decodeInlineSourceMap(t, second.Code)
	sources, _ := secondMap["sources"].([]interface{})
	if len(sources) != 1 || sources[0] != "orig.ts" {
		t.Fatalf("source map chain did not reach the original source: %v", secondMap["sources"])
	}
}

func TestDedupTransformLogReportsEachDiagnosticOnce(t *testing.T) {
	base := logger.NewDeferLog(logger.DeferLogAll, nil)
	log := dedupTransformLog(base)

	first := logger.Msg{Kind: logger.Error, Data: logger.MsgData{
		Text:     "Same diagnostic",
		Location: &logger.MsgLocation{Line: 3, Column: 7},
	}}
	log.AddMsg(first)
	log.AddMsg(first) // exact repeat from a second recovery path

	// Same text at a different location is a distinct report and must survive.
	otherLocation := first
	otherLocation.Data.Location = &logger.MsgLocation{Line: 9, Column: 1}
	log.AddMsg(otherLocation)

	msgs := log.Done()
	if len(msgs) != 2 {
		t.Fatalf("expected 2 unique diagnostics, got %d: %+v", len(msgs), msgs)
	}
	if !log.HasErrors() {
		t.Fatal("deduped log must still report that an error occurred")
	}
}

func TestSourceMapClosureValidation(t *testing.T) {
	validMap := []byte(`{"version":3,"sources":["a.ts"],"mappings":"AAAA"}`)
	if !sourceMapDocumentIsClosed(nil) || !sourceMapDocumentIsClosed([]byte{}) {
		t.Fatal("empty maps should count as closed")
	}
	if !sourceMapDocumentIsClosed(validMap) {
		t.Fatal("valid source map should close")
	}
	if sourceMapDocumentIsClosed([]byte(`{not json`)) {
		t.Fatal("invalid JSON must not close")
	}
	if sourceMapDocumentIsClosed([]byte(`{"version":2,"mappings":"AAAA"}`)) {
		t.Fatal("source map version 2 must not close")
	}
	if sourceMapDocumentIsClosed([]byte(`{"version":3}`)) {
		t.Fatal("source map without mappings must not close")
	}

	closedInline := []byte("var x = 1;\n//# sourceMappingURL=data:application/json;base64," +
		base64.StdEncoding.EncodeToString(validMap) + "\n")
	if !inlineSourceMapsAreClosed(closedInline) {
		t.Fatal("valid inline map should close")
	}

	cssInline := []byte("body{color:red}\n/*# sourceMappingURL=data:application/json;base64," +
		base64.StdEncoding.EncodeToString(validMap) + " */\n")
	if !inlineSourceMapsAreClosed(cssInline) {
		t.Fatal("valid CSS-style inline map should close")
	}

	corruptInline := []byte("var x = 1;\n//# sourceMappingURL=data:application/json;base64,!!!not-base64!!!\n")
	if inlineSourceMapsAreClosed(corruptInline) {
		t.Fatal("corrupt inline map must not close")
	}

	// A user string literal containing the prefix with garbage payload must
	// not invalidate the real map comment that esbuild appends last.
	realMap := base64.StdEncoding.EncodeToString(validMap)
	decoyAndReal := []byte("var s = \"sourceMappingURL=data:application/json;base64,!!!garbage!!!\";\n" +
		"var x = 1;\n//# sourceMappingURL=data:application/json;base64," + realMap + "\n")
	if !inlineSourceMapsAreClosed(decoyAndReal) {
		t.Fatal("the final real inline map must close despite a decoy prefix in user code")
	}

	if generatedSourceMapsCanClose(closedInline, nil) != true {
		t.Fatal("combined closure check should pass for inline-only output")
	}
	if generatedSourceMapsCanClose([]byte("code"), []byte(`{bad`)) {
		t.Fatal("combined closure check must fail when the external map is broken")
	}
}
