package main

import (
	"testing"
	"time"
)

func TestTaskbarClicksAlternateMiniAndTaskbarWithNormalWindowBetween(t *testing.T) {
	a := &App{}
	mode := WindowModeWindow
	for _, want := range []WindowMode{WindowModeMini, WindowModeWindow, WindowModeTaskbar, WindowModeWindow, WindowModeMini, WindowModeWindow} {
		next, focusOnly := a.nativeMinimizeTarget(mode, true)
		if next != want || focusOnly {
			t.Fatalf("taskbar click from %q = %q, focus only %v; want %q", mode, next, focusOnly, want)
		}
		mode = next
		a.storeNativeWindowMode(mode)
	}
}

func TestValidWindowMode(t *testing.T) {
	for _, mode := range []WindowMode{WindowModeTaskbar, WindowModeMini, WindowModeWindow} {
		if !validWindowMode(mode) {
			t.Errorf("%q must be valid", mode)
		}
	}
	for _, mode := range []WindowMode{"", "unknown", "Window", "fullscreen"} {
		if validWindowMode(mode) {
			t.Errorf("%q must be invalid", mode)
		}
	}
}

func TestMiniTransitionMovesAndResizesInBothDirections(t *testing.T) {
	full := winRect{Left: -1600, Top: -100, Right: -400, Bottom: 700}
	mini := winRect{Left: 120, Top: 620, Right: 440, Bottom: 700}
	midpoint := winRect{Left: -740, Top: 260, Right: 20, Bottom: 700}
	for _, direction := range []struct {
		name     string
		from, to winRect
	}{
		{"shrink", full, mini},
		{"expand", mini, full},
	} {
		t.Run(direction.name, func(t *testing.T) {
			for _, step := range []struct {
				progress float64
				want     winRect
			}{
				{-0.1, direction.from},
				{0, direction.from},
				{0.5, midpoint},
				{1, direction.to},
				{1.1, direction.to},
			} {
				if got := interpolateWindowRect(direction.from, direction.to, step.progress); got != step.want {
					t.Fatalf("bounds at %.1f = %+v, want %+v", step.progress, got, step.want)
				}
			}
		})
	}
}

func TestNormalRestoreTargetKeepsMaximizedAndFitsNormalBounds(t *testing.T) {
	// The task bar occupies the top 40 px: workspace and screen coordinates differ.
	mon := desktopMonitor{DeviceName: "secondary", MonitorArea: winRect{Left: -1920, Top: -1080, Right: 0, Bottom: 0},
		WorkArea: winRect{Left: -1920, Top: -1040, Right: 0, Bottom: 0}}
	fitted := winRect{Left: -1500, Top: -900, Right: -700, Bottom: -300}
	placementFor := func(showCmd uint32) windowPlacement {
		// Off every real monitor, so the source workspace offset does not apply.
		return windowPlacement{Length: 44, ShowCmd: showCmd, Flags: 2,
			RcNormalPosition: winRect{Left: -100000, Top: -100000, Right: -99000, Bottom: -99400}}
	}

	if normal, target := normalRestoreTarget(fitted, windowPlacement{}, mon); target != fitted || normal.Length != 0 {
		t.Fatalf("without placement: target %+v, want saved bounds %+v", target, fitted)
	}
	normal, target := normalRestoreTarget(fitted, placementFor(swShowMaximized), mon)
	if target != mon.WorkArea || normal.ShowCmd != swShowMaximized {
		t.Fatalf("maximized: target %+v show %d, want work area and maximized", target, normal.ShowCmd)
	}
	normal, target = normalRestoreTarget(fitted, placementFor(2), mon)
	want := winRect{Left: -1920, Top: -1040, Right: -920, Bottom: -440}
	if target != want || normal.ShowCmd != swShowNormal || normal.Flags&2 != 0 {
		t.Fatalf("normal: target %+v show %d flags %d, want %+v shown normally", target, normal.ShowCmd, normal.Flags, want)
	}
	if got := (winRect{Left: want.Left, Top: want.Top - 40, Right: want.Right, Bottom: want.Bottom - 40}); normal.RcNormalPosition != got {
		t.Fatalf("workspace placement %+v, want %+v", normal.RcNormalPosition, got)
	}
}

func TestFitWindowRect(t *testing.T) {
	work := winRect{Left: -1920, Top: -1080, Right: 0, Bottom: -40}
	for _, tc := range []struct {
		name       string
		rect, want winRect
	}{
		{"already on negative monitor", winRect{Left: -1800, Top: -900, Right: -800, Bottom: -200}, winRect{Left: -1800, Top: -900, Right: -800, Bottom: -200}},
		{"clamp left and top", winRect{Left: -2200, Top: -1200, Right: -1200, Bottom: -500}, winRect{Left: -1920, Top: -1080, Right: -920, Bottom: -380}},
		{"clamp right and bottom", winRect{Left: -500, Top: -400, Right: 500, Bottom: 300}, winRect{Left: -1000, Top: -740, Right: 0, Bottom: -40}},
		{"oversize", winRect{Left: -3000, Top: -1500, Right: 1000, Bottom: 500}, work},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fitWindowRect(tc.rect, work); got != tc.want {
				t.Errorf("fit = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestAutoMiniExemptsTaskbar(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	for _, mode := range []WindowMode{WindowModeTaskbar} {
		t.Run(string(mode), func(t *testing.T) {
			a := &App{windowMode: mode, desktopState: desktopState{unfocusedSince: now.Add(-time.Hour)}}
			if a.shouldAutoMiniLocked(now, false) {
				t.Fatal("exempt mode triggered auto-mini")
			}
			if !a.unfocusedSince.IsZero() {
				t.Fatal("exempt mode retained the unfocused timer")
			}
			if a.shouldAutoMiniLocked(now.Add(time.Hour), false) {
				t.Fatal("exempt mode triggered auto-mini after waiting")
			}
			a.windowMode = WindowModeWindow
			if a.shouldAutoMiniLocked(now.Add(time.Hour), false) {
				t.Fatal("return to window should start a fresh timer")
			}
			if !a.shouldAutoMiniLocked(now.Add(time.Hour+10*time.Minute), false) {
				t.Fatal("window should auto-mini after the new threshold")
			}
		})
	}
}

func TestWindowModeDirectChoiceIsIdempotent(t *testing.T) {
	for _, mode := range []WindowMode{WindowModeTaskbar, WindowModeMini, WindowModeWindow} {
		a := &App{windowMode: mode}
		got, err := a.SetWindowMode(mode)
		if err != nil || got != mode {
			t.Fatalf("idempotent %s: %s, %v", mode, got, err)
		}
	}
	a := &App{windowMode: WindowModeMini}
	if mode, err := a.SetWindowMode("invalid"); err == nil || mode != WindowModeMini {
		t.Fatal("invalid mode changed confirmed state")
	}
}

func TestMiniSnapRequiresProximityToBothEdges(t *testing.T) {
	monitor := desktopMonitor{DeviceName: "secondary", WorkArea: winRect{Left: -1600, Top: -90, Right: 0, Bottom: 800}, DPI: 144}
	for _, tc := range []struct {
		name       string
		left, top  int32
		wantCorner string
	}{
		{"near top left", -1560, -50, "top-left"},
		{"near bottom right", -499, 663, "bottom-right"},
		{"top edge only", -740, -85, ""},
		{"left edge only", -1597, 400, ""},
		{"center", -810, 250, ""},
		{"outside scaled corner threshold", -1550, -50, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, x, y, name, corner := findMagneticSnapCorner([]desktopMonitor{monitor}, tc.left, tc.top, 480, 120)
			if corner != tc.wantCorner || ok != (tc.wantCorner != "") {
				t.Fatalf("corner = %q, want %q", corner, tc.wantCorner)
			}
			if ok {
				wantX, wantY := int32(-1600), int32(-90)
				if tc.wantCorner == "bottom-right" {
					wantX, wantY = -480, 680
				}
				if name != monitor.DeviceName || x != wantX || y != wantY {
					t.Fatalf("snap = %q (%d,%d), want %q (%d,%d)", name, x, y, monitor.DeviceName, wantX, wantY)
				}
			}
		})
	}
}

func TestMiniWindowFreePositionSurvivesResizeAndSettingsReload(t *testing.T) {
	a := testApp(t)
	a.windowMode = WindowModeMini
	monitor, _ := resolveMonitorOrPrimary("")
	work := monitor.WorkArea
	drop := winRect{Left: work.Left + 150, Top: work.Top + 210, Right: work.Left + 470, Bottom: work.Top + 268}
	a.onMiniWindowMoved(freeMiniWindowPlacement(drop, monitor), a.modeRevision.Load())
	if a.settingsSaveErr != nil {
		t.Fatal(a.settingsSaveErr)
	}
	reloaded := &App{settingsPath: a.settingsPath, demoDBPath: a.demoDBPath}
	if err := reloaded.loadOrInitSettingsLocked(); err != nil {
		t.Fatal(err)
	}
	got, _ := reloaded.miniPlacementLocked().bounds(work, 320, 86)
	want := drop
	want.Bottom = want.Top + 86
	if got != want {
		t.Fatalf("resized free window = %+v, want %+v", got, want)
	}
}

func TestMiniWindowResizesAtItsCornerOrFitsIntoSmallerWorkArea(t *testing.T) {
	work := winRect{Left: -900, Top: -50, Right: -100, Bottom: 550}
	docked, _ := (miniWindowPlacement{corner: "bottom-right"}).bounds(work, 320, 86)
	if want := (winRect{Left: -420, Top: 464, Right: -100, Bottom: 550}); docked != want {
		t.Fatalf("resized docked window = %+v, want %+v", docked, want)
	}
	free, _ := (miniWindowPlacement{offset: &winPoint{X: 770, Y: 540}}).bounds(work, 320, 86)
	if free != docked {
		t.Fatalf("free window should remain reachable in a smaller work area: %+v", free)
	}
}

func TestLateMiniMoveDoesNotChangeNewerModeOrMiniVisit(t *testing.T) {
	a := &App{windowMode: WindowModeWindow}
	a.settings.DockCorner = "bottom-left"
	stale := miniWindowPlacement{monitor: "removed-monitor", corner: "top-right"}
	a.onMiniWindowMoved(stale, a.modeRevision.Load())
	a.windowMode = WindowModeMini
	a.storeNativeWindowMode(WindowModeMini)
	a.onMiniWindowMoved(stale, 0)
	if a.settings.DockCorner != "bottom-left" || a.settings.DockMonitor != "" {
		t.Fatal("stale mini callback changed newer mode preferences")
	}
}

func TestNativeMinimizeFocusesBeforeChangingGeometry(t *testing.T) {
	a := &App{}
	for _, mode := range []WindowMode{WindowModeWindow, WindowModeMini} {
		target, focus := a.nativeMinimizeTarget(mode, false)
		if target != mode || !focus {
			t.Fatalf("background %s should only focus: %s %v", mode, target, focus)
		}
	}
	target, focus := a.nativeMinimizeTarget(WindowModeTaskbar, false)
	if target != WindowModeWindow || focus {
		t.Fatal("taskbar should restore the foreground normal window")
	}
}
func TestLateNativeRequestDoesNotChangeNewerMode(t *testing.T) {
	a := &App{windowMode: WindowModeMini}
	a.storeNativeWindowMode(WindowModeMini)
	a.requestNativeWindowMode(WindowModeTaskbar, WindowModeWindow, 0)
	if a.GetWindowMode() != WindowModeMini {
		t.Fatal("stale revision changed mode")
	}
	a.requestNativeWindowMode(WindowModeTaskbar, WindowModeWindow, a.modeRevision.Load())
	if a.GetWindowMode() != WindowModeMini {
		t.Fatal("stale start mode changed mode")
	}
}
