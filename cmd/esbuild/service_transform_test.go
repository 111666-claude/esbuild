package main

import (
	"strings"
	"testing"

	"github.com/evanw/esbuild/internal/helpers"
)

// TestHandleTransformRequestTransaction verifies the long-running service
// path (used by the JavaScript/WASM APIs over stdio): a transform that fails
// late in the file must return no code or map, and the same service instance
// must continue to serve later requests correctly without accumulating
// diagnostics or half-updated state.
func TestHandleTransformRequestTransaction(t *testing.T) {
	service := serviceType{
		activeBuilds:       make(map[int]*activeBuild),
		outgoingPackets:    make(chan []byte),
		keepAliveWaitGroup: helpers.MakeThreadSafeWaitGroup(),
	}

	badSource := "function dec(target: any) { return target; }\n" +
		"export class Early { @dec x = 1; }\n" +
		"export class Late { @dec y = 2; }\n" +
		"const broken = this is not valid TypeScript;\n"
	badFlags := []interface{}{
		"--loader=ts",
		"--sourcemap=inline",
		"--sourcefile=transaction.ts",
		"--tsconfig-raw={\"compilerOptions\":{\"experimentalDecorators\":true}}",
	}
	goodSource := "export const ok: number = 1;\n"
	goodFlags := []interface{}{
		"--loader=ts",
		"--sourcemap=inline",
		"--sourcefile=good.ts",
	}

	handle := func(id uint32, input string, flags []interface{}) map[string]interface{} {
		t.Helper()
		request := map[string]interface{}{
			"inputFS": false,
			"input":   []byte(input),
			"flags":   flags,
		}
		encoded := service.handleTransformRequest(id, request)
		body, _, ok := readLengthPrefixedSlice(encoded)
		if !ok {
			t.Fatalf("request %d: invalid encoded response frame", id)
		}
		packet, ok := decodePacket(body)
		if !ok {
			t.Fatalf("request %d: invalid response packet", id)
		}
		value, ok := packet.value.(map[string]interface{})
		if !ok {
			t.Fatalf("request %d: response value is not a map: %T", id, packet.value)
		}
		return value
	}

	checkBad := func(id uint32) {
		t.Helper()
		value := handle(id, badSource, badFlags)

		if value["error"] != nil {
			t.Fatalf("request %d: protocol-level error: %v", id, value["error"])
		}
		errors, ok := value["errors"].([]interface{})
		if !ok || len(errors) != 1 {
			t.Fatalf("request %d: expected exactly 1 error, got %#v", id, value["errors"])
		}
		first := errors[0].(map[string]interface{})
		text, _ := first["text"].(string)
		if !strings.Contains(text, `Expected ";" but found "is"`) {
			t.Fatalf("request %d: unexpected diagnostic %q", id, text)
		}
		if code, _ := value["code"].(string); code != "" {
			t.Fatalf("request %d: failed transform returned %d bytes of code", id, len(code))
		}
		if m, _ := value["map"].(string); m != "" {
			t.Fatalf("request %d: failed transform returned %d bytes of map", id, len(m))
		}
		if value["codeFS"] == true || value["mapFS"] == true {
			t.Fatalf("request %d: failed transform must not spill output to the file system", id)
		}
	}

	checkGood := func(id uint32) {
		t.Helper()
		value := handle(id, goodSource, goodFlags)

		if value["error"] != nil {
			t.Fatalf("request %d: protocol-level error: %v", id, value["error"])
		}
		if errors, _ := value["errors"].([]interface{}); len(errors) != 0 {
			t.Fatalf("request %d: good transform reported errors: %v", id, errors)
		}
		code, _ := value["code"].(string)
		if len(code) == 0 || !strings.Contains(code, "sourceMappingURL=data:application/json;base64,") {
			t.Fatalf("request %d: good transform did not return mapped code (len=%d)", id, len(code))
		}
	}

	// Failure, recovery, then the same failure again: the service must keep
	// processing requests and must not repeat or accumulate diagnostics.
	checkBad(1)
	checkGood(2)
	checkBad(3)
	checkGood(4)
	checkBad(5)
}
