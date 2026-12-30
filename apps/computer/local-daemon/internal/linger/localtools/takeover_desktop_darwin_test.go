//go:build darwin

package localtools

import (
	"context"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeMachOHelper(t *testing.T, dir, name string, markers ...string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, 0xcffaedfe) // MH_MAGIC_64 (arm64/x86_64 Mach-O)
	for _, m := range markers {
		buf = append(buf, 0)
		buf = append(buf, []byte(m)...)
	}
	if err := os.WriteFile(path, buf, 0o700); err != nil {
		t.Fatalf("write fake Mach-O helper: %v", err)
	}
	return path
}

func TestMacDesktopTakeoverMixedVersionCapabilityGate(t *testing.T) {
	origDiscover := macQueryDiscoverBundledHelper
	origSwiftc := macQuerySwiftcPath
	t.Cleanup(func() {
		macQueryDiscoverBundledHelper = origDiscover
		macQuerySwiftcPath = origSwiftc
		resetMacQueryHelperForTest()
	})
	resetMacQueryHelperForTest()

	dir := t.TempDir()

	// 1. Older bundled Mach-O helper (pre-desktop-takeover) has linger-cg-query-v1
	//    but lacks window_inject_input -> MUST disable desktop takeover even if swiftc exists.
	oldBin := writeFakeMachOHelper(t, dir, "old-helper", macCGQueryProtocol, "window_display_info")
	macQueryDiscoverBundledHelper = func() string { return oldBin }
	if !binarySupportsQueryDaemon(oldBin) {
		t.Fatal("old helper should still pass binarySupportsQueryDaemon for legacy queries")
	}
	if binarySupportsDesktopTakeover(oldBin) {
		t.Fatal("old helper without window_inject_input must fail binarySupportsDesktopTakeover")
	}
	if desktopWindowTakeoverSupported() {
		t.Fatal("desktopWindowTakeoverSupported() = true with older bundled helper, want false")
	}

	// 2. Updated bundled Mach-O helper containing both linger-cg-query-v1 and
	//    window_inject_input enables desktop takeover.
	newBin := writeFakeMachOHelper(t, dir, "new-helper", macCGQueryProtocol, "window_inject_input")
	macQueryDiscoverBundledHelper = func() string { return newBin }
	if !binarySupportsDesktopTakeover(newBin) {
		t.Fatal("new helper with window_inject_input should pass binarySupportsDesktopTakeover")
	}
	if !desktopWindowTakeoverSupported() {
		t.Fatal("desktopWindowTakeoverSupported() = false with updated bundled helper, want true")
	}

	// 3. Running legacy helper that omits capabilities in its ready banner and
	//    answers unsupported_op to window_input_probe MUST disable desktop takeover
	//    and map unsupported_op to 410 BROWSER_TAKEOVER_GONE (never 409 FRAME_STALE).
	resetMacQueryHelperForTest()
	legacyScript := filepath.Join(dir, "legacy-query-daemon.sh")
	scriptBody := `#!/bin/sh
printf '{"ready":"linger-cg-query-v1"}\n'
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ -n "$id" ]; then
    printf '{"id":%s,"ok":false,"error":"unsupported_op"}\n' "$id"
  fi
done
`
	if err := os.WriteFile(legacyScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write legacy script: %v", err)
	}
	macQueryDiscoverBundledHelper = func() string { return legacyScript }
	macQuerySwiftcPath = ""

	backend := &macDesktopWindowBackend{}
	_, err := backend.probe(t.Context(), 420, 9001)
	berr, ok := asTakeoverBridgeErr(err)
	if !ok || berr.HTTPStatus != http.StatusGone || berr.Code != "BROWSER_TAKEOVER_GONE" {
		t.Fatalf("probe against legacy helper = (%+v, err=%v), want 410 BROWSER_TAKEOVER_GONE", berr, err)
	}
	if desktopWindowTakeoverSupported() {
		t.Fatal("desktopWindowTakeoverSupported() = true with running legacy helper, want false")
	}

	// 4. Running updated helper that advertises capabilities: ["desktop_takeover_v1"]
	//    reports desktopWindowTakeoverSupported() == true.
	resetMacQueryHelperForTest()
	modernScript := filepath.Join(dir, "modern-query-daemon.sh")
	modernBody := `#!/bin/sh
printf '{"ready":"linger-cg-query-v1","capabilities":["desktop_takeover_v1"]}\n'
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ -n "$id" ]; then
    printf '{"id":%s,"ok":true,"result":42.5}\n' "$id"
  fi
done
`
	if err := os.WriteFile(modernScript, []byte(modernBody), 0o700); err != nil {
		t.Fatalf("write modern script: %v", err)
	}
	macQueryDiscoverBundledHelper = func() string { return modernScript }
	secs, err := queryMacHIDIdleSeconds(t.Context())
	if err != nil || secs != 42.5 {
		t.Fatalf("queryMacHIDIdleSeconds against modern script = (%v, %v), want (42.5, nil)", secs, err)
	}
	if !desktopWindowTakeoverSupported() {
		t.Fatal("desktopWindowTakeoverSupported() = false with running modern helper advertising desktop_takeover_v1, want true")
	}
}

func TestMacCGQuerySwiftCRLFAndCapabilityBannerInvariants(t *testing.T) {
	t.Parallel()
	if !strings.Contains(macCGQuerySwiftSource, `"capabilities": [macCGQueryDesktopTakeoverCapability]`) {
		t.Fatal("mac_cg_query_darwin.swift must advertise desktop_takeover_v1 capability in ready banner")
	}
	if !strings.Contains(macCGQuerySwiftSource, "if ch == 13 && idx + 1 < utf16.count && utf16[idx + 1] == 10") {
		t.Fatal("mac_cg_query_darwin.swift must collapse CRLF pairs into a single Return keystroke")
	}
	_ = context.Background()
}
