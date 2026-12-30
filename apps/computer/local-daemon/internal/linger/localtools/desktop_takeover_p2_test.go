package localtools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/color"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
)

type fakeDesktopWindowBackend struct {
	mu          sync.Mutex
	busy        bool
	probeState  desktopWindowProbe
	probeErr    error
	bringState  *desktopWindowProbe
	bringErr    error
	frameJPEG   []byte
	frameW      int
	frameH      int
	frameErr    error
	injectFn    func(req desktopWindowInjectReq) (desktopWindowInjectOutcome, error)
	bringCalls  int
	injectCalls []desktopWindowInjectReq
}

func (f *fakeDesktopWindowBackend) checkDesktopBusy(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busy
}

func (f *fakeDesktopWindowBackend) probe(context.Context, int, uint32) (desktopWindowProbe, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeState, f.probeErr
}

func (f *fakeDesktopWindowBackend) bringToFront(context.Context, int, uint32) (desktopWindowProbe, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bringCalls++
	if f.bringErr != nil {
		return desktopWindowProbe{}, f.bringErr
	}
	if f.bringState != nil {
		return *f.bringState, nil
	}
	return f.probeState, nil
}

func (f *fakeDesktopWindowBackend) captureFrame(context.Context, int, uint32) ([]byte, int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.frameErr != nil {
		return nil, 0, 0, f.frameErr
	}
	return f.frameJPEG, f.frameW, f.frameH, nil
}

func (f *fakeDesktopWindowBackend) injectInput(_ context.Context, req desktopWindowInjectReq) (desktopWindowInjectOutcome, error) {
	f.mu.Lock()
	f.injectCalls = append(f.injectCalls, req)
	fn := f.injectFn
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return desktopWindowInjectOutcome{FrontAllowed: true}, nil
}

func decodeErrCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode bridge error JSON %q: %v", w.Body.String(), err)
	}
	return body.Code
}

func TestDesktopWindowTakeoverFourGatesErrorsAndPersistentCardLockRecovery(t *testing.T) {
	b, m, op, run := testLiveViewportFixture(t)
	jpg := makeTestJPEG(t, 400, 300, color.RGBA{R: 20, G: 80, B: 140, A: 255})
	backend := &fakeDesktopWindowBackend{
		busy: true,
		probeState: desktopWindowProbe{
			Exists:       true,
			OnScreen:     true,
			Bounds:       desktopWindowBounds{X: 100, Y: 50, Width: 400, Height: 300},
			FrontAllowed: true,
		},
		frameJPEG: jpg,
		frameW:    400,
		frameH:    300,
	}
	m.desktopBusyFn = backend.checkDesktopBusy
	m.desktopTakeoverBackendFn = func() desktopWindowBackend { return backend }

	page := newDesktopWindowTakeoverPage(420, 9001, "Calculator", "com.apple.calculator", backend)
	h := &handoff{
		desktop:            m.lane(desktopLane),
		ctx:                t.Context(),
		run:                op.takeoverRunKey(),
		id:                 "to_desk_1",
		kind:               "user_requested",
		status:             "pending",
		expires:            time.Now().Add(10 * time.Minute),
		done:               make(chan struct{}),
		page:               page,
		sessionID:          op.viewportSessionID,
		appName:            "Calculator",
		bundleID:           "com.apple.calculator",
		source:             liveViewportSourceDesktopWindow,
		allowBlindKeyboard: true,
	}
	b.mu.Lock()
	b.current = h
	b.mu.Unlock()

	callCmd := func(cmd takeoverCommand) *httptest.ResponseRecorder {
		return postBridge(b, "/browser-takeover", takeoverRequest{
			PhoneID:   "phone_1",
			SessionID: "sess_1",
			RoomID:    "room_1",
			ID:        h.id,
			Runs:      []takeoverRun{run},
			Command:   &cmd,
		}, true)
	}

	// 1. Busy desktop without forceForeground -> 409 DESKTOP_USER_ACTIVE, keeps card pending & desktopLane free.
	w := callCmd(takeoverCommand{Action: "claim"})
	if w.Code != http.StatusConflict || decodeErrCode(t, w) != "DESKTOP_USER_ACTIVE" {
		t.Fatalf("busy claim = (%d, %s), want 409 DESKTOP_USER_ACTIVE", w.Code, w.Body.String())
	}
	if h.status != "pending" || h.hasDesktop {
		t.Fatalf("busy claim must leave handoff pending without holding desktopLane: status=%q hasDesktop=%v", h.status, h.hasDesktop)
	}

	// 2. Retry claim with forceForeground: true -> 200 { lease }.
	w = callCmd(takeoverCommand{Action: "claim", ForceForeground: true})
	if w.Code != http.StatusOK {
		t.Fatalf("forced claim = (%d, %s), want 200", w.Code, w.Body.String())
	}
	var claimResp struct {
		Lease string `json:"lease"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &claimResp); err != nil || claimResp.Lease == "" {
		t.Fatalf("missing lease in claim response: %s", w.Body.String())
	}
	lease := claimResp.Lease

	// 3. Frame returns version=1, empty focus, inputBlocked="" when front.
	w = callCmd(takeoverCommand{Action: "frame", Lease: lease})
	if w.Code != http.StatusOK {
		t.Fatalf("frame = (%d, %s), want 200", w.Code, w.Body.String())
	}
	var frameResp takeoverFrame
	if err := json.Unmarshal(w.Body.Bytes(), &frameResp); err != nil || frameResp.Version != 1 || frameResp.InputBlocked != "" {
		t.Fatalf("unexpected frame response: %+v", frameResp)
	}

	// 4. Blind keyboard continuous typing works with focus="" and arms keyReady,
	//    while Escape does NOT re-arm keyReady.
	w = callCmd(takeoverCommand{Action: "text", Lease: lease, Version: frameResp.Version, Text: "42"})
	if w.Code != http.StatusOK {
		t.Fatalf("blind text 1 = (%d, %s), want 200", w.Code, w.Body.String())
	}
	var keyResp takeoverInputResult
	if err := json.Unmarshal(w.Body.Bytes(), &keyResp); err != nil || keyResp.Version != 2 {
		t.Fatalf("blind text 1 must advance version for continuous typing, got %+v", keyResp)
	}
	w = callCmd(takeoverCommand{Action: "enter", Lease: lease, Version: keyResp.Version})
	if w.Code != http.StatusOK {
		t.Fatalf("blind enter = (%d, %s), want 200", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &keyResp); err != nil || keyResp.Version != 3 {
		t.Fatalf("blind enter version = %d, want 3", keyResp.Version)
	}
	w = callCmd(takeoverCommand{Action: "escape", Lease: lease, Version: keyResp.Version})
	if w.Code != http.StatusOK {
		t.Fatalf("escape = (%d, %s), want 200", w.Code, w.Body.String())
	}
	// Next keystroke after escape MUST be rejected as FRAME_STALE until a fresh frame is fetched.
	w = callCmd(takeoverCommand{Action: "text", Lease: lease, Version: keyResp.Version, Text: "x"})
	if w.Code != http.StatusConflict || decodeErrCode(t, w) != "FRAME_STALE" {
		t.Fatalf("keystroke after escape = (%d, %s), want 409 FRAME_STALE", w.Code, w.Body.String())
	}

	// 5. Window goes behind another app -> frame reports inputBlocked="window_not_front",
	//    refocus brings it forward WITHOUT triggering DESKTOP_USER_ACTIVE (even while busy=true).
	backend.mu.Lock()
	backend.probeState.FrontAllowed = false
	backend.bringState = &desktopWindowProbe{
		Exists:       true,
		OnScreen:     true,
		Bounds:       desktopWindowBounds{X: 100, Y: 50, Width: 400, Height: 300},
		FrontAllowed: true,
	}
	backend.mu.Unlock()
	w = callCmd(takeoverCommand{Action: "frame", Lease: lease})
	if w.Code != http.StatusOK {
		t.Fatalf("unfocused frame = (%d, %s), want 200", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &frameResp); err != nil || frameResp.InputBlocked != takeoverInputBlockedWindowNotFront {
		t.Fatalf("unfocused frame inputBlocked = %q, want window_not_front", frameResp.InputBlocked)
	}
	w = callCmd(takeoverCommand{Action: "refocus", Lease: lease})
	if w.Code != http.StatusOK {
		t.Fatalf("refocus = (%d, %s), want 200", w.Code, w.Body.String())
	}
	var refocusResp takeoverInputResult
	if err := json.Unmarshal(w.Body.Bytes(), &refocusResp); err != nil || refocusResp.InputBlocked != "" {
		t.Fatalf("refocus resp = %+v, want inputBlocked=''", refocusResp)
	}

	// 6. 409A security blocks (SECURE_INPUT_BLOCKED / SYSTEM_PROMPT_BLOCKED / ELEVATED_WINDOW_BLOCKED)
	//    keep the lease alive and stay controlled.
	backend.mu.Lock()
	backend.probeState.FrontAllowed = true
	backend.mu.Unlock()
	for _, errCode := range []string{"SECURE_INPUT_BLOCKED", "SYSTEM_PROMPT_BLOCKED", "ELEVATED_WINDOW_BLOCKED"} {
		w = callCmd(takeoverCommand{Action: "frame", Lease: lease})
		if w.Code != http.StatusOK {
			t.Fatalf("frame before %s failed: %d", errCode, w.Code)
		}
		_ = json.Unmarshal(w.Body.Bytes(), &frameResp)
		backend.mu.Lock()
		codeCopy := errCode
		backend.injectFn = func(desktopWindowInjectReq) (desktopWindowInjectOutcome, error) {
			return desktopWindowInjectOutcome{}, newTakeoverConflictErr(codeCopy, "blocked")
		}
		backend.mu.Unlock()
		w = callCmd(takeoverCommand{Action: "text", Lease: lease, Version: frameResp.Version, Text: "secret"})
		if w.Code != http.StatusConflict || decodeErrCode(t, w) != errCode {
			t.Fatalf("expected 409 %s, got (%d, %s)", errCode, w.Code, w.Body.String())
		}
		if h.status != "controlled" || h.lease != lease {
			t.Fatalf("409A %s must preserve controlled lease, got status=%q", errCode, h.status)
		}
	}

	// 7. 409B DESKTOP_LOCKED on persistent white card releases lease & desktopLane
	//    and reverts h.status to "pending" (NEVER "lost"), allowing direct retry after unlock.
	backend.mu.Lock()
	backend.injectFn = nil
	backend.probeState.DesktopLocked = true
	backend.mu.Unlock()
	w = callCmd(takeoverCommand{Action: "frame", Lease: lease})
	if w.Code != http.StatusConflict || decodeErrCode(t, w) != "DESKTOP_LOCKED" {
		t.Fatalf("locked frame = (%d, %s), want 409 DESKTOP_LOCKED", w.Code, w.Body.String())
	}
	b.mu.Lock()
	stAfterLock := h.status
	heldAfterLock := h.hasDesktop
	b.mu.Unlock()
	if stAfterLock != "pending" || heldAfterLock {
		t.Fatalf("409B DESKTOP_LOCKED must revert persistent card to pending & free desktopLane, got status=%q hasDesktop=%v", stAfterLock, heldAfterLock)
	}

	// Unlock computer -> same card ID can be claimed again directly.
	backend.mu.Lock()
	backend.probeState.DesktopLocked = false
	backend.busy = false
	backend.mu.Unlock()
	w = callCmd(takeoverCommand{Action: "claim"})
	if w.Code != http.StatusOK {
		t.Fatalf("re-claim after unlock = (%d, %s), want 200", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &claimResp)
	lease = claimResp.Lease

	// 8. 410 WINDOW_CLOSED transitions handoff to terminal "lost".
	backend.mu.Lock()
	backend.probeState.Exists = false
	backend.mu.Unlock()
	w = callCmd(takeoverCommand{Action: "frame", Lease: lease})
	if w.Code != http.StatusGone || decodeErrCode(t, w) != "WINDOW_CLOSED" {
		t.Fatalf("closed window frame = (%d, %s), want 410 WINDOW_CLOSED", w.Code, w.Body.String())
	}
	if h.status != "lost" {
		t.Fatalf("closed window status = %q, want lost", h.status)
	}
}

func TestLiveViewportObserveUpgradeDesktopWindowLifecycleAndRollback(t *testing.T) {
	origEveryday := everydayChromePID
	everydayChromePID = func(context.Context) (int, string, error) { return 0, "", nil }
	t.Cleanup(func() { everydayChromePID = origEveryday })

	b, m, op, run := testLiveViewportFixture(t)
	jpg := makeTestJPEG(t, 400, 300, color.RGBA{R: 50, G: 120, B: 60, A: 255})
	backend := &fakeDesktopWindowBackend{
		probeState: desktopWindowProbe{
			Exists:       true,
			OnScreen:     true,
			Bounds:       desktopWindowBounds{X: 0, Y: 0, Width: 400, Height: 300},
			FrontAllowed: true,
		},
		frameJPEG: jpg,
		frameW:    400,
		frameH:    300,
	}
	m.desktopBusyFn = backend.checkDesktopBusy
	m.desktopTakeoverBackendFn = func() desktopWindowBackend { return backend }
	m.captureLiveViewportFrameFn = func(context.Context, *operation, liveViewportCaptureSpec) ([]byte, int, int, error) {
		return jpg, 400, 300, nil
	}
	m.recordComputerUseWindow(op, 420, "com.apple.Notes", "Notes", 9001)

	// 1. Shared everyday browser PID must NOT expose canTakeover=true.
	m.setSharedWindow("com.google.Chrome", 420, 9001)
	w := postBridge(b, "/live-viewport", liveViewportRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1", Runs: []takeoverRun{run},
	}, true)
	var lvResp liveViewportResponse
	_ = json.Unmarshal(w.Body.Bytes(), &lvResp)
	if lvResp.Viewport == nil || lvResp.Viewport.CanTakeover {
		t.Fatalf("shared everyday browser window must keep canTakeover=false, got %+v", lvResp.Viewport)
	}
	// Clear shared window -> normal native app window has canTakeover=true.
	m.mu.Lock()
	clear(m.sharedWindows)
	m.mu.Unlock()
	w = postBridge(b, "/live-viewport", liveViewportRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1", Runs: []takeoverRun{run},
	}, true)
	_ = json.Unmarshal(w.Body.Bytes(), &lvResp)
	if lvResp.Viewport == nil || !lvResp.Viewport.CanTakeover || !lvResp.Viewport.AllowBlindKeyboard {
		t.Fatalf("native desktop_window must expose canTakeover=true & allowBlindKeyboard=true, got %+v", lvResp.Viewport)
	}

	// 2. 1-step observe -> controlled upgrade returns lease directly, skips /pending push alert,
	//    marks originatedFromObserve=true, and freezes pauseGate budget.
	w = postBridge(b, "/live-viewport/control", liveViewportControlRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
		ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
	}, true)
	if w.Code != http.StatusOK {
		t.Fatalf("takeover upgrade = (%d, %s), want 200", w.Code, w.Body.String())
	}
	var ctrlResp liveViewportControlResponse
	if err := json.Unmarshal(w.Body.Bytes(), &ctrlResp); err != nil || ctrlResp.Lease == "" || ctrlResp.Takeover == nil || !ctrlResp.Takeover.OriginatedFromObserve {
		t.Fatalf("unexpected upgrade response: %+v", ctrlResp)
	}
	if !op.pauseGate.IsPaused() {
		t.Fatal("expected pauseGate paused during observe-originated takeover")
	}
	// /browser-takeover/pending must omit observe-originated takeovers.
	b.mu.Lock()
	if id := b.pendingID(); id != "" {
		b.mu.Unlock()
		t.Fatalf("pendingID() = %q for observe-originated takeover, want empty", id)
	}
	b.mu.Unlock()

	// 3. Explicit return sets X-Takeover-Originated-From-Observe header, resumes pauseGate,
	//    bumps revision, and releases desktopLane synchronously before returning 200.
	revBefore := op.pauseGate.Revision()
	w = postBridge(b, "/browser-takeover", takeoverRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
		ID: ctrlResp.Takeover.ID, Runs: []takeoverRun{run},
		Command: &takeoverCommand{Action: "return", Lease: ctrlResp.Lease},
	}, true)
	if w.Code != http.StatusOK {
		t.Fatalf("observe-upgrade return = (%d, %s), want 200", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Takeover-Originated-From-Observe") != "true" {
		t.Fatalf("missing X-Takeover-Originated-From-Observe header: %q", w.Header().Get("X-Takeover-Originated-From-Observe"))
	}
	if op.pauseGate.IsPaused() {
		t.Fatal("pauseGate must resume immediately after observe-upgrade return")
	}
	if op.pauseGate.Revision() <= revBefore {
		t.Fatalf("pauseGate revision must advance on observe-upgrade return (before=%d after=%d)", revBefore, op.pauseGate.Revision())
	}

	// 4. Re-upgrade, then release (app backgrounded): must destroy temp handle (NO orphan pending!)
	//    and drop cleanly back to observing (paused: true).
	w = postBridge(b, "/live-viewport/control", liveViewportControlRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
		ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
	}, true)
	if w.Code != http.StatusOK {
		t.Fatalf("second takeover upgrade = (%d, %s), want 200", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ctrlResp)
	w = postBridge(b, "/browser-takeover", takeoverRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
		ID: ctrlResp.Takeover.ID, Runs: []takeoverRun{run},
		Command: &takeoverCommand{Action: "release", Lease: ctrlResp.Lease},
	}, true)
	if w.Code != http.StatusOK {
		t.Fatalf("observe-upgrade release = (%d, %s), want 200", w.Code, w.Body.String())
	}
	if !op.pauseGate.IsPaused() {
		t.Fatal("observe-upgrade release must drop back to observing (paused: true)")
	}
	w = postBridge(b, "/live-viewport", liveViewportRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1", Runs: []takeoverRun{run},
	}, true)
	_ = json.Unmarshal(w.Body.Bytes(), &lvResp)
	if lvResp.Viewport == nil || lvResp.Viewport.Mode != liveViewportModeObserving || !lvResp.Viewport.Paused {
		t.Fatalf("after observe-upgrade release viewport = %+v, want observing (paused: true)", lvResp.Viewport)
	}

	// 5. Failed upgrade while already paused MUST NOT unpause pauseGate on rollback.
	backend.mu.Lock()
	backend.busy = true
	backend.mu.Unlock()
	w = postBridge(b, "/live-viewport/control", liveViewportControlRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
		ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
	}, true)
	if w.Code != http.StatusConflict || decodeErrCode(t, w) != "DESKTOP_USER_ACTIVE" {
		t.Fatalf("busy upgrade = (%d, %s), want 409 DESKTOP_USER_ACTIVE", w.Code, w.Body.String())
	}
	if !op.pauseGate.IsPaused() {
		t.Fatal("failed upgrade when wasAlreadyPaused=true must keep pauseGate paused")
	}
}

func TestLiveViewportObserveUpgradeAgentBrowserLifecycleAndCloseRace(t *testing.T) {
	jpg := makeTestJPEG(t, 400, 300, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	cdpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		attached := false
		width := 1280.0
		height := 800.0
		for {
			var req struct {
				ID        uint64          `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			switch req.Method {
			case "Target.getTargets":
				_ = conn.WriteJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{
							{"type": "page", "targetId": "target_1", "url": "https://example.com/login", "attached": attached},
						},
					},
				})
			case "Target.attachToTarget":
				attached = true
				_ = conn.WriteJSON(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "cdp_sess_1"},
				})
			case "Target.detachFromTarget":
				attached = false
				_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Page.getFrameTree":
				_ = conn.WriteJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]any{
								"id":             "target_1",
								"loaderId":       "loader_1",
								"url":            "https://example.com/login",
								"securityOrigin": "https://example.com",
							},
						},
					},
				})
			case "Page.getLayoutMetrics":
				_ = conn.WriteJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result": map[string]any{
						"cssVisualViewport": map[string]any{
							"clientWidth":  width,
							"clientHeight": height,
							"pageX":        0,
							"pageY":        0,
							"scale":        1,
						},
						"cssContentSize": map[string]any{
							"width":  width,
							"height": height,
						},
					},
				})
			case "Emulation.setDeviceMetricsOverride":
				var p struct {
					Width  float64 `json:"width"`
					Height float64 `json:"height"`
				}
				if json.Unmarshal(req.Params, &p) == nil && p.Width > 0 && p.Height > 0 {
					width, height = p.Width, p.Height
				}
				_ = conn.WriteJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
			case "Page.createIsolatedWorld":
				_ = conn.WriteJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result":    map[string]any{"executionContextId": 1},
				})
			case "Runtime.evaluate":
				_ = conn.WriteJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result":    map[string]any{"result": map[string]any{"type": "number", "value": 0}},
				})
			case "Page.captureScreenshot":
				_ = conn.WriteJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result":    map[string]any{"data": base64.StdEncoding.EncodeToString(jpg)},
				})
			default:
				_ = conn.WriteJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
			}
		}
	}))
	defer cdpServer.Close()
	wsURL := "ws" + strings.TrimPrefix(cdpServer.URL, "http")

	t.Run("failed viewport setup resumes proxy and keeps observing frame healthy", func(t *testing.T) {
		b, m, op, run := testLiveViewportFixture(t)
		proxy := &nativeCDPProxy{active: true, pages: map[string]string{"s1": "target_1"}}
		op.nativeBrowser = &nativeBrowser{webSocketEndpoint: wsURL, done: make(chan struct{})}
		op.nativeProxy = proxy
		op.pages.mu.Lock()
		op.pages.url = "https://example.com/login"
		op.pages.targetID = "target_1"
		op.pages.mu.Unlock()
		op.recordViewportAgentBrowser(op.nativeBrowser, proxy)

		m.captureLiveViewportFrameFn = func(context.Context, *operation, liveViewportCaptureSpec) ([]byte, int, int, error) {
			return jpg, 400, 300, nil
		}
		m.pinTakeoverPageFn = func(_ context.Context, targetOp *operation, rawURL string) (*takeoverPage, error) {
			targetOp.nativeProxy.pause()
			targetOp.pages.setReturnedTarget("target_1", takeoverOrigin(rawURL))
			return &takeoverPage{origin: takeoverOrigin(rawURL), targetID: "target_1"}, nil
		}
		w := postBridge(b, "/live-viewport/control", liveViewportControlRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
		}, true)
		if w.Code != http.StatusGone {
			t.Fatalf("expected 410 when fake takeoverPage has no CDP websocket, got %d (%s)", w.Code, w.Body.String())
		}
		proxy.mu.Lock()
		active := proxy.active
		proxy.mu.Unlock()
		if !active {
			t.Fatal("nativeProxy was not resumed after failed agent_browser upgrade")
		}
		if op.pauseGate.IsPaused() {
			t.Fatal("pauseGate was not rolled back after failed agent_browser upgrade")
		}
		fw := postBridge(b, "/live-viewport/frame", liveViewportFrameRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run},
		}, true)
		if fw.Code != http.StatusOK {
			t.Fatalf("frame after rollback = %d, want 200", fw.Code)
		}
	})

	t.Run("release keeps returnedTarget for paused frame and second upgrade; return keeps returnedTarget for Agent", func(t *testing.T) {
		b, m, op, run := testLiveViewportFixture(t)
		proxy := &nativeCDPProxy{active: true, pages: map[string]string{"s1": "target_1"}}
		op.nativeBrowser = &nativeBrowser{webSocketEndpoint: wsURL, done: make(chan struct{})}
		op.nativeProxy = proxy
		op.pages.mu.Lock()
		op.pages.url = "https://example.com/login"
		op.pages.targetID = "target_1"
		op.pages.mu.Unlock()
		op.recordViewportAgentBrowser(op.nativeBrowser, proxy)

		var pinCalls int
		m.pinTakeoverPageFn = func(ctx context.Context, targetOp *operation, rawURL string) (*takeoverPage, error) {
			pinCalls++
			// Mirror real pinTakeoverPage: drop Playwright, forget current(), record returnedTarget.
			if targetOp.nativeProxy != nil {
				targetOp.nativeProxy.pause()
			}
			targetOp.pages.forgetBeforeReturn()
			targetOp.pages.setReturnedTarget("target_1", takeoverOrigin(rawURL))
			p := &takeoverPage{origin: takeoverOrigin(rawURL), targetID: "target_1", wsEndpoint: wsURL}
			if err := p.connect(ctx, targetOp.nativeBrowser); err != nil {
				return nil, err
			}
			var attachedResp struct{ SessionID string }
			if err := p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": p.targetID, "flatten": true}, &attachedResp); err != nil {
				return nil, err
			}
			p.sessionID = attachedResp.SessionID
			return p, nil
		}

		// 1st observe -> takeover upgrade.
		w := postBridge(b, "/live-viewport/control", liveViewportControlRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
		}, true)
		if w.Code != http.StatusOK {
			t.Fatalf("1st agent_browser upgrade = (%d, %s), want 200", w.Code, w.Body.String())
		}
		var ctrlResp liveViewportControlResponse
		_ = json.Unmarshal(w.Body.Bytes(), &ctrlResp)

		// Release drops back to observing (paused=true) while preserving returnedTarget.
		rw := postBridge(b, "/browser-takeover", takeoverRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ID: ctrlResp.Takeover.ID, Runs: []takeoverRun{run},
			Command: &takeoverCommand{Action: "release", Lease: ctrlResp.Lease},
		}, true)
		if rw.Code != http.StatusOK {
			t.Fatalf("release = (%d, %s), want 200", rw.Code, rw.Body.String())
		}
		retID, retOrigin := op.pages.returnedTarget()
		if retID != "target_1" || retOrigin != "https://example.com" {
			t.Fatalf("returnedTarget after release = (%q, %q), want (target_1, https://example.com)", retID, retOrigin)
		}
		if !op.pauseGate.IsPaused() {
			t.Fatal("pauseGate must remain paused after release")
		}
		// While paused with returnedTarget preserved, read-only observing frame still succeeds via returnedTarget.
		fw := postBridge(b, "/live-viewport/frame", liveViewportFrameRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run},
		}, true)
		if fw.Code != http.StatusOK {
			t.Fatalf("paused frame after release = %d, want 200", fw.Code)
		}

		// 2nd upgrade (now with op.pages.current() empty & op.browser == nil) must succeed using real pinReturnedTakeoverPage.
		m.pinTakeoverPageFn = nil
		op.nativeProxy = nil // Also simulate pooled session where dropBrowserSession cleared nativeProxy.
		w = postBridge(b, "/live-viewport/control", liveViewportControlRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
		}, true)
		if w.Code != http.StatusOK {
			t.Fatalf("2nd agent_browser upgrade via pinReturnedTakeoverPage = (%d, %s), want 200", w.Code, w.Body.String())
		}
		_ = json.Unmarshal(w.Body.Bytes(), &ctrlResp)

		// Explicit return resumes pauseGate while preserving returnedTarget so Agent must run browser_snapshot.
		rw = postBridge(b, "/browser-takeover", takeoverRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ID: ctrlResp.Takeover.ID, Runs: []takeoverRun{run},
			Command: &takeoverCommand{Action: "return", Lease: ctrlResp.Lease},
		}, true)
		if rw.Code != http.StatusOK {
			t.Fatalf("return = (%d, %s), want 200", rw.Code, rw.Body.String())
		}
		if op.pauseGate.IsPaused() {
			t.Fatal("pauseGate must resume after explicit return")
		}
		retID, retOrigin = op.pages.returnedTarget()
		if retID != "target_1" || retOrigin != "https://example.com" {
			t.Fatalf("returnedTarget after return = (%q, %q), want preserved for BROWSER_OBSERVE_REQUIRED", retID, retOrigin)
		}
		if pinCalls != 1 {
			t.Fatalf("initial pinCalls = %d, want 1", pinCalls)
		}
	})

	t.Run("concurrent op.close waits for monitorObserveTakeover without racing op.nativeProxy", func(t *testing.T) {
		b, m, op, run := testLiveViewportFixture(t)
		proxy := &nativeCDPProxy{active: true, server: &http.Server{}, pages: map[string]string{"s1": "target_1"}}
		op.nativeBrowser = &nativeBrowser{webSocketEndpoint: wsURL, done: make(chan struct{})}
		op.nativeProxy = proxy
		op.pages.setReturnedTarget("target_1", "https://example.com")
		op.recordViewportAgentBrowser(op.nativeBrowser, proxy)

		w := postBridge(b, "/live-viewport/control", liveViewportControlRequest{
			PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1",
			ViewportSessionID: op.viewportSessionID, Runs: []takeoverRun{run}, Action: "takeover",
		}, true)
		if w.Code != http.StatusOK {
			t.Fatalf("upgrade before op.close = (%d, %s), want 200", w.Code, w.Body.String())
		}
		// op.close() cancels op.ctx, waits on op.active.Wait() for monitorObserveTakeover
		// cleanupFn to finish, and only then tears down op.nativeProxy.
		if err := op.close(); err != nil {
			t.Fatalf("op.close() error = %v", err)
		}
		if op.viewportTakeoverBusy.Load() {
			t.Fatal("viewportTakeoverBusy remained true after op.close() waited for monitorObserveTakeover")
		}
		m.mu.Lock()
		delete(m.operations, op)
		m.mu.Unlock()
	})
}

func TestRequestTakeoverPermissionTargetAndEverydayBrowserIsolation(t *testing.T) {
	origEveryday := everydayChromePID
	origLookupApp := lookupPIDAppInfo
	origLookupStart := lookupPIDStart
	origOwner := lookupWindowOwnerPID
	t.Cleanup(func() {
		everydayChromePID = origEveryday
		lookupPIDAppInfo = origLookupApp
		lookupPIDStart = origLookupStart
		lookupWindowOwnerPID = origOwner
	})

	const (
		pidSettings   = 41001
		pidUnapproved = 41002
		pidApproved   = 41003
		pidChrome     = 41004
	)
	everydayChromePID = func(context.Context) (int, string, error) {
		return pidChrome, "/Applications/Google Chrome.app", nil
	}
	lookupPIDStart = func(context.Context, int) (string, error) { return "Mon Dec 28 10:00:00 2026", nil }
	lookupPIDAppInfo = func(_ context.Context, pid int) (string, string, bool) {
		switch pid {
		case pidSettings:
			return "com.apple.systempreferences", "System Settings", true
		case pidUnapproved:
			return "com.example.unapproved", "UnapprovedApp", true
		case pidApproved:
			return "com.apple.calculator", "Calculator", true
		case pidChrome:
			return "com.google.Chrome", "Google Chrome", true
		default:
			return "", "", false
		}
	}
	lookupWindowOwnerPID = func(_ context.Context, wid int) (int, bool, error) {
		switch wid {
		case 8001:
			return pidSettings, true, nil
		case 8002:
			return pidUnapproved, true, nil
		case 8003:
			return pidApproved, true, nil
		case 8004:
			return pidChrome, true, nil
		default:
			return 0, false, nil
		}
	}

	_, m, op, _ := testLiveViewportFixture(t)
	backend := &fakeDesktopWindowBackend{
		probeState: desktopWindowProbe{
			Exists:       true,
			OnScreen:     true,
			Bounds:       desktopWindowBounds{X: 0, Y: 0, Width: 400, Height: 300},
			FrontAllowed: true,
		},
	}
	m.desktopTakeoverBackendFn = func() desktopWindowBackend { return backend }

	// 1. Browser URL request_takeover resolves as AppAgnostic and is allowed by Reviewer.
	browserTarget := op.resolveAppTarget(t.Context(), "request_takeover", json.RawMessage(`{"kind":"user_requested","url":"https://example.com/auth"}`))
	if browserTarget == nil || !browserTarget.AppAgnostic || browserTarget.DenyReason != "" {
		t.Fatalf("browser URL request_takeover target = %+v, want AppAgnostic=true", browserTarget)
	}
	askReq := &takeoverAskRequester{}
	reviewer := &permission.Reviewer{
		Requester:            askReq,
		ApprovedComputerApps: map[string]bool{"com.apple.calculator": true},
		ResolveComputerTarget: func(ctx context.Context, toolName, input string) *permission.Desktop {
			return op.resolveAppTarget(ctx, strings.TrimPrefix(toolName, "mcp__computer__"), json.RawMessage(input))
		},
	}
	verdict := reviewer.Review(t.Context(), permission.Request{
		Action: permission.Action{
			Tool:  "mcp__computer__request_takeover",
			Input: `{"kind":"user_requested","url":"https://example.com/auth"}`,
		},
	})
	if verdict.Decision != permission.Allow {
		t.Fatalf("browser URL request_takeover verdict = %+v, want Allow", verdict)
	}

	if runtime.GOOS == "darwin" {
		// 2. Protected macOS app (System Settings) MUST be denied without asking.
		verdict = reviewer.Review(t.Context(), permission.Request{
			Action: permission.Action{
				Tool:  "mcp__computer__request_takeover",
				Input: `{"kind":"user_requested","pid":41001,"window_id":8001}`,
			},
		})
		if verdict.Decision != permission.Deny {
			t.Fatalf("protected app request_takeover verdict = %+v, want Deny", verdict)
		}

		// 3. Unapproved macOS app MUST hit remote permission review (never silently Allow).
		verdict = reviewer.Review(t.Context(), permission.Request{
			Action: permission.Action{
				Tool:  "mcp__computer__request_takeover",
				Input: `{"kind":"user_requested","pid":41002,"window_id":8002}`,
			},
		})
		if askReq.calls != 1 || verdict.Decision == permission.Allow {
			t.Fatalf("unapproved app request_takeover verdict = %+v (askCalls=%d), want remote review prompt (not Allow)", verdict, askReq.calls)
		}

		// 4. Approved macOS app MUST be Allowed.
		verdict = reviewer.Review(t.Context(), permission.Request{
			Action: permission.Action{
				Tool:  "mcp__computer__request_takeover",
				Input: `{"kind":"user_requested","pid":41003,"window_id":8003}`,
			},
		})
		if verdict.Decision != permission.Allow {
			t.Fatalf("approved app request_takeover verdict = %+v, want Allow", verdict)
		}

		// 5. Running everyday Chrome PID MUST be Denied by permission review AND rejected by offerDesktopWindowTakeover.
		verdict = reviewer.Review(t.Context(), permission.Request{
			Action: permission.Action{
				Tool:  "mcp__computer__request_takeover",
				Input: `{"kind":"user_requested","pid":41004,"window_id":8004}`,
			},
		})
		if verdict.Decision != permission.Deny {
			t.Fatalf("everyday Chrome request_takeover verdict = %+v, want Deny", verdict)
		}
		if _, ok := op.offerDesktopWindowTakeover(t.Context(), "user_requested", pidChrome, 8004); ok {
			t.Fatal("offerDesktopWindowTakeover must reject running everyday Chrome PID")
		}
	}

	// 6. Untracked explicit (pid, wid) without prior read/tracking or approval MUST be rejected.
	if _, ok := op.offerDesktopWindowTakeover(t.Context(), "user_requested", pidUnapproved, 8002); ok {
		t.Fatal("offerDesktopWindowTakeover must reject untracked unapproved (pid, wid)")
	}
	if _, ok := op.offerDesktopWindowTakeover(t.Context(), "user_requested", pidSettings, 8001); ok {
		t.Fatal("offerDesktopWindowTakeover must reject protected macOS app")
	}
}

type takeoverAskRequester struct {
	calls int
}

func (r *takeoverAskRequester) Request(_ string, _ map[string]any, respond func(json.RawMessage) error) error {
	r.calls++
	return respond(json.RawMessage(`{"decision":"deny","message":"denied by test"}`))
}

func (r *takeoverAskRequester) Forget(string) {}

func TestDecisionSettlePreservesPendingDesktopCardOn409Conflict(t *testing.T) {
	b, m, op, run := testLiveViewportFixture(t)
	backend := &fakeDesktopWindowBackend{
		probeState: desktopWindowProbe{DesktopLocked: true},
	}
	m.desktopTakeoverBackendFn = func() desktopWindowBackend { return backend }
	page := newDesktopWindowTakeoverPage(420, 9001, "Calculator", "com.apple.calculator", backend)
	h := &handoff{
		desktop:            m.lane(desktopLane),
		ctx:                t.Context(),
		run:                op.takeoverRunKey(),
		id:                 "to_settle_1",
		kind:               "user_requested",
		status:             "pending",
		expires:            time.Now().Add(10 * time.Minute),
		done:               make(chan struct{}),
		page:               page,
		sessionID:          op.viewportSessionID,
		appName:            "Calculator",
		bundleID:           "com.apple.calculator",
		source:             liveViewportSourceDesktopWindow,
		allowBlindKeyboard: true,
	}
	b.mu.Lock()
	b.current = h
	b.mu.Unlock()

	settle := func() *httptest.ResponseRecorder {
		return postBridge(b, "/browser-takeover/decision-settle", takeoverDecisionSettleRequest{
			ID:     h.id,
			RunID:  run.RunID,
			Action: "return",
		}, true)
	}

	// 1. Locked computer -> 409 Conflict; card MUST remain pending (never lost).
	w := settle()
	if w.Code != http.StatusConflict {
		t.Fatalf("decision-settle while locked = (%d, %s), want 409", w.Code, w.Body.String())
	}
	b.mu.Lock()
	st := h.status
	b.mu.Unlock()
	if st != "pending" {
		t.Fatalf("handoff status after locked decision-settle = %q, want pending", st)
	}

	// 2. Missing accessibility permission -> 409 Conflict; card MUST remain pending.
	backend.mu.Lock()
	backend.probeState = desktopWindowProbe{Exists: true, PermissionDenied: true}
	backend.mu.Unlock()
	w = settle()
	if w.Code != http.StatusConflict {
		t.Fatalf("decision-settle without accessibility = (%d, %s), want 409", w.Code, w.Body.String())
	}
	b.mu.Lock()
	st = h.status
	b.mu.Unlock()
	if st != "pending" {
		t.Fatalf("handoff status after permission-denied decision-settle = %q, want pending", st)
	}

	// 3. Unlock + restore window -> decision-settle succeeds with 200 returned.
	backend.mu.Lock()
	backend.probeState = desktopWindowProbe{
		Exists:       true,
		OnScreen:     true,
		Bounds:       desktopWindowBounds{X: 0, Y: 0, Width: 400, Height: 300},
		FrontAllowed: true,
	}
	backend.mu.Unlock()
	w = settle()
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"returned"`)) {
		t.Fatalf("decision-settle after unlock = (%d, %s), want 200 returned", w.Code, w.Body.String())
	}
}

func TestOfferRequestTakeoverDesktopWindowCoverNoLaneHoldAndBusyMutex(t *testing.T) {
	origEveryday := everydayChromePID
	everydayChromePID = func(context.Context) (int, string, error) { return 0, "", nil }
	t.Cleanup(func() { everydayChromePID = origEveryday })

	b, m, op, run := testLiveViewportFixture(t)
	jpg := makeTestJPEG(t, 400, 300, color.RGBA{R: 15, G: 90, B: 200, A: 255})
	backend := &fakeDesktopWindowBackend{
		probeState: desktopWindowProbe{
			Exists:       true,
			OnScreen:     true,
			Bounds:       desktopWindowBounds{X: 10, Y: 20, Width: 400, Height: 300},
			FrontAllowed: true,
		},
		frameJPEG: jpg,
		frameW:    400,
		frameH:    300,
	}
	m.desktopTakeoverBackendFn = func() desktopWindowBackend { return backend }
	m.recordComputerUseWindow(op, 555, "com.apple.calculator", "Calculator", 7777)

	done := make(chan json.RawMessage, 1)
	go func() {
		res, ok := op.offerRequestTakeover(t.Context(), json.RawMessage(`{"kind":"user_requested"}`))
		if !ok {
			done <- nil
			return
		}
		done <- res
	}()

	// Wait for handoff to publish in pending state.
	var publishedID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		if b.current != nil && b.current.status == "pending" {
			publishedID = b.current.id
			b.mu.Unlock()
			break
		}
		b.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if publishedID == "" {
		t.Fatal("desktop offerRequestTakeover did not publish pending handoff")
	}

	// desktopLane MUST remain free while waiting in pending state.
	laneCtx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, releaseLane, err := m.holdLane(laneCtx, desktopLane)
	if err != nil {
		t.Fatalf("desktopLane must not be held while pending: %v", err)
	}
	releaseLane()

	// Concurrent offerRequestTakeover MUST return TAKEOVER_BUSY without overwriting b.current.
	busyRes, ok := op.offerRequestTakeover(t.Context(), json.RawMessage(`{"kind":"user_requested"}`))
	if !ok || !bytes.Contains(busyRes, []byte("TAKEOVER_BUSY")) {
		t.Fatalf("concurrent offerRequestTakeover = (%v, %s), want TAKEOVER_BUSY", ok, busyRes)
	}
	b.mu.Lock()
	stillSame := b.current != nil && b.current.id == publishedID
	b.mu.Unlock()
	if !stillSame {
		t.Fatal("concurrent offerRequestTakeover overwrote active b.current")
	}

	// Verify cover JPEG is served and state reports desktop_window + allowBlindKeyboard.
	cw := postBridge(b, "/browser-takeover/cover", takeoverCoverRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1", ID: publishedID, Runs: []takeoverRun{run},
	}, true)
	if cw.Code != http.StatusOK || len(cw.Body.Bytes()) == 0 {
		t.Fatalf("desktop takeover cover = (%d, len=%d), want 200 non-empty JPEG", cw.Code, len(cw.Body.Bytes()))
	}

	// Return from card settles offerRequestTakeover cleanly with takeover=returned.
	rw := postBridge(b, "/browser-takeover", takeoverRequest{
		PhoneID: "phone_1", SessionID: "sess_1", RoomID: "room_1", ID: publishedID, Runs: []takeoverRun{run},
		Command: &takeoverCommand{Action: "return"},
	}, true)
	if rw.Code != http.StatusOK {
		t.Fatalf("return pending desktop takeover = (%d, %s), want 200", rw.Code, rw.Body.String())
	}
	select {
	case res := <-done:
		if !bytes.Contains(res, []byte(`"takeover":"returned"`)) {
			t.Fatalf("offerRequestTakeover result = %s, want takeover=returned", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for offerRequestTakeover to return")
	}
}

func TestDesktopWindowClaimSystemPromptAndFrameRecheckErrors(t *testing.T) {
	jpg := makeTestJPEG(t, 400, 300, color.RGBA{R: 20, G: 80, B: 140, A: 255})
	bounds := desktopWindowBounds{X: 100, Y: 50, Width: 400, Height: 300}

	// 1. System prompt active during bringToFront with valid real bounds must let
	//    claim() succeed so mobile can fetch frame() and enter degraded system_prompt UI.
	backend := &fakeDesktopWindowBackend{
		probeState: desktopWindowProbe{
			Exists:             true,
			OnScreen:           true,
			Bounds:             bounds,
			FrontAllowed:       false,
			SystemPromptActive: true,
		},
		bringState: &desktopWindowProbe{
			Exists:             true,
			OnScreen:           true,
			Bounds:             bounds,
			FrontAllowed:       false,
			SystemPromptActive: true,
		},
		frameJPEG: jpg,
		frameW:    400,
		frameH:    300,
	}
	page := newDesktopWindowTakeoverPage(420, 9001, "Calculator", "com.apple.calculator", backend)
	if err := page.claim(t.Context(), false); err != nil {
		t.Fatalf("claim with active system prompt and valid bounds failed: %v", err)
	}
	frame, err := page.frame(t.Context())
	if err != nil {
		t.Fatalf("frame with active system prompt failed: %v", err)
	}
	if frame.InputBlocked != takeoverInputBlockedSystemPrompt {
		t.Fatalf("frame.InputBlocked = %q, want %q", frame.InputBlocked, takeoverInputBlockedSystemPrompt)
	}

	// 2. When captureFrame fails, re-probe maps Elevated and SystemPromptActive
	//    explicitly instead of falling back to FRAME_STALE.
	for _, tc := range []struct {
		name     string
		probe    desktopWindowProbe
		wantCode string
	}{
		{
			name: "elevated",
			probe: desktopWindowProbe{
				Exists:   true,
				OnScreen: true,
				Bounds:   bounds,
				Elevated: true,
			},
			wantCode: "ELEVATED_WINDOW_BLOCKED",
		},
		{
			name: "system_prompt",
			probe: desktopWindowProbe{
				Exists:             true,
				OnScreen:           true,
				Bounds:             bounds,
				SystemPromptActive: true,
			},
			wantCode: "SYSTEM_PROMPT_BLOCKED",
		},
	} {
		backend.mu.Lock()
		backend.probeState = tc.probe
		backend.frameErr = errors.New("capture blocked")
		backend.mu.Unlock()
		_, err := page.frame(t.Context())
		berr, ok := asTakeoverBridgeErr(err)
		if !ok || berr.HTTPStatus != http.StatusConflict || berr.Code != tc.wantCode {
			t.Fatalf("capture failure recheck (%s) = (%+v, ok=%v), want 409 %s", tc.name, berr, ok, tc.wantCode)
		}
	}
}

func TestObserveTakeoverUpgradePreservesPauseOn409B(t *testing.T) {
	origEveryday := everydayChromePID
	everydayChromePID = func(context.Context) (int, string, error) { return 0, "", nil }
	t.Cleanup(func() { everydayChromePID = origEveryday })

	for _, tc := range []struct {
		name           string
		probe          desktopWindowProbe
		busy           bool
		wantCode       string
		wantPausedPost bool
	}{
		{
			name:           "DESKTOP_LOCKED keeps agent paused",
			probe:          desktopWindowProbe{DesktopLocked: true},
			wantCode:       "DESKTOP_LOCKED",
			wantPausedPost: true,
		},
		{
			name:           "ACCESSIBILITY_PERMISSION_REQUIRED keeps agent paused",
			probe:          desktopWindowProbe{PermissionDenied: true, Exists: true},
			wantCode:       "ACCESSIBILITY_PERMISSION_REQUIRED",
			wantPausedPost: true,
		},
		{
			name: "DESKTOP_USER_ACTIVE rolls back pause when agent was running",
			probe: desktopWindowProbe{
				Exists:       true,
				OnScreen:     true,
				Bounds:       desktopWindowBounds{X: 10, Y: 10, Width: 300, Height: 200},
				FrontAllowed: true,
			},
			busy:           true,
			wantCode:       "DESKTOP_USER_ACTIVE",
			wantPausedPost: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m, op, run := testLiveViewportFixture(t)
			jpg := makeTestJPEG(t, 300, 200, color.RGBA{R: 30, G: 60, B: 90, A: 255})
			backend := &fakeDesktopWindowBackend{
				busy:       tc.busy,
				probeState: tc.probe,
				frameJPEG:  jpg,
				frameW:     300,
				frameH:     200,
			}
			m.desktopBusyFn = backend.checkDesktopBusy
			m.desktopTakeoverBackendFn = func() desktopWindowBackend { return backend }
			m.captureLiveViewportFrameFn = func(context.Context, *operation, liveViewportCaptureSpec) ([]byte, int, int, error) {
				return jpg, 300, 200, nil
			}
			m.recordComputerUseWindow(op, 555, "com.apple.calculator", "Calculator", 7777)

			w := postBridge(b, "/live-viewport/control", liveViewportControlRequest{
				PhoneID:           "phone_1",
				SessionID:         "sess_1",
				RoomID:            "room_1",
				ViewportSessionID: op.viewportSessionID,
				Action:            "takeover",
				Runs:              []takeoverRun{run},
			}, true)
			if w.Code != http.StatusConflict || decodeErrCode(t, w) != tc.wantCode {
				t.Fatalf("upgrade response = (%d, %s), want 409 %s", w.Code, w.Body.String(), tc.wantCode)
			}
			if got := op.pauseGate.IsPaused(); got != tc.wantPausedPost {
				t.Fatalf("pauseGate.IsPaused() = %v, want %v", got, tc.wantPausedPost)
			}
			// desktopLane and b.reserving must both be cleanly released.
			b.mu.Lock()
			reserving := b.reserving
			b.mu.Unlock()
			if reserving {
				t.Fatal("b.reserving remained true after failed observe upgrade")
			}
			laneCtx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			_, releaseLane, err := m.holdLane(laneCtx, desktopLane)
			if err != nil {
				t.Fatalf("desktopLane leaked after failed observe upgrade: %v", err)
			}
			releaseLane()
		})
	}
}
