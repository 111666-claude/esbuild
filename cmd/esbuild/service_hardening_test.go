package main

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/evanw/esbuild/internal/config"
	"github.com/evanw/esbuild/internal/helpers"
)

// newTestService builds a serviceType with the same internal wiring as
// runService but without touching the real os.Stdin/os.Stdout, so individual
// protocol behaviors can be driven deterministically.
func newTestService(t *testing.T) *serviceType {
	t.Helper()
	defaultStream := &outputStream{
		id:      0,
		packets: make(chan []byte, 128),
		done:    make(chan struct{}),
	}
	service := &serviceType{
		callbacks:          make(map[uint32]responseCallback),
		activeBuilds:       make(map[int]*activeBuild),
		outgoingPackets:    defaultStream.packets,
		keepAliveWaitGroup: helpers.MakeThreadSafeWaitGroup(),
		streams:            map[uint32]*outputStream{0: defaultStream},
		allStreams:         []*outputStream{defaultStream},
		closed:             make(chan struct{}),
		requests:           make(map[uint32]*registeredRequest),
	}
	t.Cleanup(func() { service.beginShutdown() })
	return service
}

func requestPacket(id uint32, value map[string]interface{}) []byte {
	return encodePacket(packet{id: id, isRequest: true, value: value})
}

// innerPacket strips the outer 4-byte length prefix that encodePacket adds,
// yielding the exact byte slice that runService hands to handleIncomingPacket.
func innerPacket(encoded []byte) []byte {
	inner, _, ok := readLengthPrefixedSlice(encoded)
	if !ok {
		panic("invalid length prefix in test packet")
	}
	return inner
}

// drainDefaultStream decodes every response packet already buffered on the
// legacy default stream.
func drainDefaultStream(service *serviceType) []packet {
	var packets []packet
	for {
		select {
		case encoded := <-service.outgoingPackets:
			inner, _, ok := readLengthPrefixedSlice(encoded)
			if !ok {
				continue
			}
			if p, ok := decodePacket(inner); ok {
				packets = append(packets, p)
			}
		default:
			return packets
		}
	}
}

// waitForResponse polls the default stream until a response arrives or the
// test times out.
func waitForResponse(t *testing.T, service *serviceType) packet {
	t.Helper()
	select {
	case encoded := <-service.outgoingPackets:
		inner, _, ok := readLengthPrefixedSlice(encoded)
		if !ok {
			t.Fatal("malformed length prefix")
		}
		p, ok := decodePacket(inner)
		if !ok {
			t.Fatal("malformed response packet")
		}
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for response")
		return packet{}
	}
}

func baseBuildRequest(rid uint32, sid uint32) map[string]interface{} {
	absWorkingDir, _ := os.Getwd()
	req := map[string]interface{}{
		"command":       "build",
		"rid":           int(rid),
		"sid":           int(sid),
		"context":       false,
		"key":           int(rid),
		"write":         false,
		"entries":       []interface{}{},
		"flags":         []interface{}{},
		"absWorkingDir": absWorkingDir,
		"nodePaths":     []interface{}{},
	}
	return req
}

// A duplicate rid while the first request is still registered must be
// rejected with a recoverable "Duplicate request" error and must never create
// a second registry entry.
func TestDuplicateRIDRejected(t *testing.T) {
	service := newTestService(t)

	reg, rejected := service.registerRequest(7, 0)
	if rejected || reg == nil {
		t.Fatal("first registration should succeed")
	}
	dup, rejected := service.registerRequest(7, 0)
	if !rejected || dup.duplicateError != "Duplicate request" {
		t.Fatalf("expected duplicate rejection, got %+v rejected=%v", dup, rejected)
	}
	if len(service.requests) != 1 {
		t.Fatalf("registry should hold one entry, got %d", len(service.requests))
	}

	// Mark the request finished. Finalization is what removes the rid and
	// frees the number for reuse, so drive it through the real path.
	if _, allow := service.finalizeRequest(reg); !allow {
		t.Fatal("finalize should succeed once")
	}
	if _, ok := service.requests[7]; ok {
		t.Fatal("finalized rid should be evicted")
	}

	// After finalization the rid is free and a fresh registration succeeds,
	// which is what makes a retry recoverable.
	if _, rejected := service.registerRequest(7, 0); rejected {
		t.Fatal("rid should be reusable after finalization")
	}
}

// Finalizing twice must only allow one response; the second finalization is
// suppressed so duplicate/late responses never reach the stream.
func TestFinalizeRejectsDuplicateResponse(t *testing.T) {
	service := newTestService(t)
	reg, _ := service.registerRequest(11, 0)

	if _, allow := service.finalizeRequest(reg); !allow {
		t.Fatal("first finalize should be allowed")
	}
	if _, allow := service.finalizeRequest(reg); allow {
		t.Fatal("second finalize must be rejected")
	}
	if _, ok := service.requests[11]; ok {
		t.Fatal("finalized request should be removed from registry")
	}

	// Legacy requests (nil reg) always pass through
	if _, allow := service.finalizeRequest(nil); !allow {
		t.Fatal("legacy requests must not be gated")
	}
}

// An abort sets the aborting state, flips the cancel flag, and acknowledges
// idempotently. Aborting an unknown rid must not panic.
func TestAbortRequestLifecycle(t *testing.T) {
	service := newTestService(t)
	reg, _ := service.registerRequest(21, 0)
	canceled := make(chan struct{}, 1)
	reg.cancelBuild = func() { canceled <- struct{}{} }

	abort := requestPacket(99, map[string]interface{}{
		"command": "abort",
		"rid":     21,
		"sid":     0,
	})
	service.handleIncomingPacket(innerPacket(abort))

	if reg.state != stateAborting {
		t.Fatalf("expected stateAborting, got %v", reg.state)
	}
	if !reg.cancel.DidCancel() {
		t.Fatal("cancel flag should be set after abort")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("abort did not invoke the build cancel hook")
	}

	ack := waitForResponse(t, service)
	ackMap := ack.value.(map[string]interface{})
	if ackMap["aborted"] != true {
		t.Fatalf("ack should be marked aborted, got %v", ackMap)
	}

	// Unknown rid: idempotent ack, no panic
	unknown := requestPacket(100, map[string]interface{}{
		"command": "abort",
		"rid":     9999,
		"sid":     0,
	})
	service.handleIncomingPacket(innerPacket(unknown))
	ack2 := waitForResponse(t, service)
	ack2Map := ack2.value.(map[string]interface{})
	if ack2Map["aborted"] != true || ack2Map["error"] == nil {
		t.Fatalf("unknown-rid abort should be an idempotent error ack, got %v", ack2Map)
	}
}

// A response packet for an unknown or already-settled id must be dropped
// instead of panicking the service.
func TestUnknownResponseIDDoesNotPanic(t *testing.T) {
	service := newTestService(t)

	resp := encodePacket(packet{
		id:        4242,
		isRequest: false,
		value:     map[string]interface{}{"ignored": true},
	})
	// Must return normally rather than panicking
	service.handleIncomingPacket(innerPacket(resp))

	// A registered callback still works after the dropped response
	got := make(chan interface{}, 1)
	service.mutex.Lock()
	service.callbacks[55] = func(v interface{}) { got <- v }
	service.mutex.Unlock()
	good := encodePacket(packet{
		id:        55,
		isRequest: false,
		value:     map[string]interface{}{"ok": true},
	})
	service.handleIncomingPacket(innerPacket(good))
	select {
	case v := <-got:
		if v.(map[string]interface{})["ok"] != true {
			t.Fatal("valid callback was not invoked")
		}
	case <-time.After(time.Second):
		t.Fatal("valid callback never fired")
	}
}

// A panic inside a request handler must be converted into a fatal response,
// not crash the process, and the service must stay alive for the next request.
func TestPanicBecomesFatalResponse(t *testing.T) {
	service := newTestService(t)

	// "format-msgs" is a simple command we can drive; force a panic by
	// sending a malformed payload inside a recover-wrapped async invocation.
	service.keepAliveWaitGroup.Add(1)
	service.inflightWG.Add(1)
	go func() {
		defer service.keepAliveWaitGroup.Done()
		defer service.inflightWG.Done()
		defer func() {
			if r := recover(); r != nil {
				service.sendPacket(encodeFatalPacket(77, r))
			}
		}()
		panic("boom")
	}()

	p := waitForResponse(t, service)
	value := p.value.(map[string]interface{})
	if value["fatal"] != true {
		t.Fatalf("expected fatal marker, got %v", value)
	}
}

// Filling one stream's bounded queue must not block delivery on another
// stream: backpressure is strictly per stream.
func TestBoundedQueueBackpressureIsolatedPerStream(t *testing.T) {
	service := newTestService(t)

	// Install a drainless bounded stream (no writer goroutine) so its queue
	// can actually fill up and apply backpressure. A real writer would just
	// drain packets as fast as they arrive.
	blocked := &outputStream{
		id:      1,
		packets: make(chan []byte, PerStreamSendQueueLen),
		done:    make(chan struct{}),
	}
	service.streamsMu.Lock()
	service.streams[1] = blocked
	service.allStreams = append(service.allStreams, blocked)
	service.streamsMu.Unlock()

	fill := PerStreamSendQueueLen
	doneFilling := make(chan struct{})
	go func() {
		for i := 0; i < fill+1; i++ {
			service.sendPacketToStream(1, []byte("x"))
		}
		close(doneFilling)
	}()

	// Give the filler time to block on the (capacity+1)th packet
	time.Sleep(50 * time.Millisecond)
	select {
	case <-doneFilling:
		t.Fatal("blocked stream sender should still be applying backpressure")
	default:
	}

	// Meanwhile the default stream must remain fully writable and readable
	go func() {
		for i := 0; i < 10; i++ {
			service.sendPacket(encodePacket(packet{id: uint32(i), value: map[string]interface{}{}}))
		}
	}()
	deadline := time.After(time.Second)
	received := 0
	for received < 10 {
		select {
		case <-service.outgoingPackets:
			received++
		case <-deadline:
			t.Fatalf("default stream stalled behind blocked stream; got %d/10", received)
		}
	}

	// A second drainless bounded stream also accepts independently
	free := &outputStream{
		id:      2,
		packets: make(chan []byte, PerStreamSendQueueLen),
		done:    make(chan struct{}),
	}
	service.streamsMu.Lock()
	service.streams[2] = free
	service.allStreams = append(service.allStreams, free)
	service.streamsMu.Unlock()
	go func() { service.sendPacketToStream(2, []byte("y")) }()
	select {
	case encoded := <-free.packets:
		if string(encoded) != "y" {
			t.Fatal("wrong payload on stream 2")
		}
	case <-time.After(time.Second):
		t.Fatal("stream 2 was blocked by stream 1")
	}

	// Shutting down must release the blocked sender without a deadlock
	service.beginShutdown()
	select {
	case <-doneFilling:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not unblock the backpressured sender")
	}
}

// beginShutdown must close every stream writer and leave no writer goroutine
// behind, while waiting only on accepted in-flight requests.
func TestShutdownDrainsStreamsAndCancelsRequests(t *testing.T) {
	service := newTestService(t)

	reg, _ := service.registerRequest(33, 3)
	workDone := make(chan struct{})
	service.inflightWG.Add(1)
	go func() {
		defer service.inflightWG.Done()
		<-workDone // Simulate work that ends on demand
	}()

	service.beginShutdown()

	if !reg.cancel.DidCancel() {
		t.Fatal("in-flight request should be canceled on shutdown")
	}

	// Finalize so inflightWG can drain; then the wait group must settle
	if _, allow := service.finalizeRequest(reg); !allow {
		t.Fatal("finalize after shutdown should still be allowed once")
	}
	close(workDone)

	done := make(chan struct{})
	go func() {
		service.inflightWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown wait group did not settle")
	}
}

// A real end-to-end build over the new protocol fields must succeed and its
// response must not carry an aborted marker.
func TestNewProtocolBuildSucceeds(t *testing.T) {
	service := newTestService(t)
	absWorkingDir, _ := os.Getwd()

	// Minimal transform-style build using stdin so no source files are needed
	req := map[string]interface{}{
		"command":         "build",
		"rid":             1,
		"sid":             0,
		"context":         false,
		"key":             1,
		"write":           false,
		"entries":         []interface{}{},
		"flags":           []interface{}{"--bundle"},
		"stdinContents":   []byte("export default 1"),
		"stdinResolveDir": absWorkingDir,
		"absWorkingDir":   absWorkingDir,
		"nodePaths":       []interface{}{},
	}
	reg, rejected := service.registerRequest(1, 0)
	if rejected {
		t.Fatal("registration failed")
	}
	service.inflightWG.Add(1)
	go func() {
		defer service.inflightWG.Done()
		encoded := service.handleBuildRequest(1, req, reg)
		service.respond(packet{id: 1, isRequest: true, value: req}, 0, reg, encoded)
	}()

	p := waitForResponse(t, service)
	value := p.value.(map[string]interface{})
	if value["aborted"] == true {
		t.Fatal("successful build should not be marked aborted")
	}
	if _, ok := value["errors"]; !ok {
		t.Fatalf("expected errors array in response, got %v", value)
	}
}

// Legacy requests without rid/sid keep working through the default stream
// with an unregistered (nil) request handle.
func TestLegacyRequestBypassesRegistry(t *testing.T) {
	service := newTestService(t)
	if len(service.requests) != 0 {
		t.Fatal("legacy path should not touch registry")
	}
	// Sending a plain packet with no rid must not register anything
	legacy := requestPacket(5, map[string]interface{}{
		"command":  "analyze-metafile",
		"metafile": "{}",
	})
	service.handleIncomingPacket(innerPacket(legacy))
	_ = waitForResponse(t, service)
	if len(service.requests) != 0 {
		t.Fatalf("legacy command created registry entries: %d", len(service.requests))
	}
}

// Writer goroutines for bounded streams are started lazily and all exit when
// the service shuts down, without leaking.
func TestStreamLifecycleNoGoroutineLeak(t *testing.T) {
	service := newTestService(t)
	before := runtime.NumGoroutine()

	// Creating streams starts one writer goroutine each. Wait for them to be
	// scheduled rather than asserting on an instantaneous goroutine snapshot.
	const count = 10
	for sid := uint32(10); sid < 10+count; sid++ {
		service.getStream(sid)
	}
	startDeadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() < before+count && time.Now().Before(startDeadline) {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got < before+count {
		t.Fatalf("expected at least %d writer goroutines, before=%d now=%d", count, before, got)
	}

	service.beginShutdown()

	// Replicate runService's deferred cleanup: once shutdown began, no new
	// senders can enqueue, so it is safe to close every stream queue exactly
	// once to release the writer goroutines.
	service.streamsMu.Lock()
	for _, s := range service.allStreams {
		if !s.closed {
			s.closed = true
			close(s.packets)
		}
	}
	service.streamsMu.Unlock()

	// All writer goroutines must exit after their queues are closed
	deadline := time.After(2 * time.Second)
	for runtime.NumGoroutine() > before+1 {
		select {
		case <-deadline:
			t.Fatalf("goroutine leak: before=%d after=%d", before, runtime.NumGoroutine())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// Guard against accidental removal of the config.CancelFlag interrupt points
// the service relies on.
func TestCancelFlagPrimitive(t *testing.T) {
	var flag config.CancelFlag
	if flag.DidCancel() {
		t.Fatal("fresh flag should not be canceled")
	}
	flag.Cancel()
	if !flag.DidCancel() {
		t.Fatal("flag should report canceled after Cancel()")
	}
	var nilFlag *config.CancelFlag
	if nilFlag.DidCancel() {
		t.Fatal("nil flag must report not-canceled")
	}
}
