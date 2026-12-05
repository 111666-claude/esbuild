package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/evanw/esbuild/internal/logger"
)

// This file implements the transactional boundary around the Transform API.
//
// A transform runs parsing, TypeScript/JSX/decorator lowering, linking,
// printing and source-map generation as one unit of work. All of those phases
// mutate ASTs and assemble output files that are private to the request. The
// resulting bytes are only committed to the TransformResult once the whole
// file is error-free and every generated source map can be closed as a valid
// document. If any phase fails late in the file (for example decorator or
// target lowering after earlier statements were already rewritten), the
// working set is discarded: callers never receive a partially rewritten AST's
// output, and a source map that still points at the original positions is
// never returned.
//
// Per-request state (parser symbol tables, the linker graph and its symbol
// map, the parse cache set and the output buffers) is local to a single
// transform and becomes unreachable when the call returns, including on the
// failure/cancellation paths, so there is no temporary symbol table left
// behind to leak into a later request.

// dedupTransformLog wraps a log so that the same diagnostic is reported at
// most once. Error recovery and a later lowering/validation pass can both
// describe the same underlying problem (the parser recovers from a syntax
// error and continues, after which a feature check reports the same root
// cause). The first occurrence delivered to the log is the one with the
// earliest real source location because the parse cache replays messages in
// location-sorted order.
func dedupTransformLog(log logger.Log) logger.Log {
	var mutex sync.Mutex
	seen := make(map[string]struct{})

	return logger.Log{
		Level:     log.Level,
		Overrides: log.Overrides,

		AddMsg: func(msg logger.Msg) {
			key := diagnosticDedupKey(msg)

			mutex.Lock()
			if _, ok := seen[key]; ok {
				mutex.Unlock()
				return
			}
			seen[key] = struct{}{}
			mutex.Unlock()

			log.AddMsg(msg)
		},

		HasErrors: log.HasErrors,
		Peek:      log.Peek,
		Done:      log.Done,
	}
}

// diagnosticDedupKey identifies two diagnostics that are the same report:
// same severity and message ID, same text, same primary location, and the
// same attached notes. Distinct diagnostics at different locations (for
// example the same unsupported target feature in two classes) have different
// keys and are both retained.
func diagnosticDedupKey(msg logger.Msg) string {
	var key bytes.Buffer
	fmt.Fprintf(&key, "%d|%d|%s", msg.Kind, msg.ID, msg.Data.Text)
	if loc := msg.Data.Location; loc != nil {
		fmt.Fprintf(&key, "|%s|%s|%d|%d|%d",
			loc.File.Abs, loc.File.Rel, loc.Line, loc.Column, loc.Length)
	}
	for _, note := range msg.Notes {
		key.WriteString("||note|")
		key.WriteString(note.Text)
		if loc := note.Location; loc != nil {
			fmt.Fprintf(&key, "|%s|%d|%d|%d",
				loc.File.Abs, loc.Line, loc.Column, loc.Length)
		}
	}
	return key.String()
}

// sourceMapDocument is the subset of the Source Map v3 document that the
// transaction needs to verify before committing a map.
type sourceMapDocument struct {
	Version  int             `json:"version"`
	Mappings json.RawMessage `json:"mappings"`
}

// sourceMapDocumentIsClosed reports whether data is a complete, parseable
// Source Map v3 document. An empty slice means no map was generated and is
// therefore considered closed.
func sourceMapDocumentIsClosed(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	var document sourceMapDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return false
	}
	return document.Version == 3 && len(document.Mappings) > 0
}

const inlineSourceMapPrefix = "sourceMappingURL=data:application/json;base64,"

// inlineSourceMapsAreClosed validates the inline source map embedded as a
// data URL in the generated code. esbuild appends its sourceMappingURL comment
// as the final line of the output chunk (after banners/footers), so the last
// occurrence of the prefix is the map esbuild generated. Checking only that
// final comment avoids tripping over user code that happens to contain the
// same prefix inside a string literal.
func inlineSourceMapsAreClosed(code []byte) bool {
	marker := []byte(inlineSourceMapPrefix)
	index := bytes.LastIndex(code, marker)
	if index < 0 {
		return true
	}

	payload := code[index+len(marker):]

	// The data URL runs to the end of the line or to the end of a CSS block
	// comment ("*/"), whichever comes first.
	end := len(payload)
	if newline := bytes.IndexAny(payload, "\r\n"); newline >= 0 && newline < end {
		end = newline
	}
	if commentEnd := bytes.Index(payload[:end], []byte("*/")); commentEnd >= 0 {
		end = commentEnd
	}

	encoded := bytes.TrimSpace(payload[:end])
	decoded, err := base64.StdEncoding.DecodeString(string(encoded))
	if err != nil {
		return false
	}
	return sourceMapDocumentIsClosed(decoded)
}

// generatedSourceMapsCanClose verifies the external map file (when requested)
// and any map embedded inline in the code. It is the final commit-time check
// for the "source map can be closed" part of the transaction.
func generatedSourceMapsCanClose(code, externalMap []byte) bool {
	return sourceMapDocumentIsClosed(externalMap) && inlineSourceMapsAreClosed(code)
}
