package main

import (
	"errors"
	"math"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// The taskbar activates background windows in place. Foreground clicks restore
// the normal window from either reduced mode and alternate the next reduction.
func (a *App) nativeMinimizeTarget(mode WindowMode, foreground bool) (target WindowMode, focusOnly bool) {
	if mode != WindowModeTaskbar && !foreground {
		return mode, true
	}
	if mode != WindowModeWindow {
		return WindowModeWindow, false
	}
	if a.nextMinimizeToTaskbar.Load() {
		return WindowModeTaskbar, false
	}
	return WindowModeMini, false
}
func validWindowMode(mode WindowMode) bool {
	return mode == WindowModeTaskbar || mode == WindowModeMini || mode == WindowModeWindow
}

// A read-only atomic mirror lets synchronous HWND callbacks capture the confirmed
// start mode without taking mu. Only the controller writes this mirror.
func (a *App) nativeWindowMode() WindowMode {
	switch a.nativeMode.Load() {
	case 1:
		return WindowModeMini
	case 2:
		return WindowModeTaskbar
	default:
		return WindowModeWindow
	}
}
func (a *App) storeNativeWindowMode(mode WindowMode) {
	var code uint32
	if mode == WindowModeMini {
		code = 1
		a.nextMinimizeToTaskbar.Store(true)
	} else if mode == WindowModeTaskbar {
		code = 2
		a.nextMinimizeToTaskbar.Store(false)
	}
	a.nativeMode.Store(code)
	a.modeRevision.Add(1)
}
func (a *App) currentWindowModeLocked() WindowMode {
	if a.windowMode != "" {
		return a.windowMode
	}
	return WindowModeWindow
}
func (a *App) GetWindowMode() WindowMode {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.currentWindowModeLocked()
}

// modeMu queues real requests rather than discarding them with a busy flag.
// Subclass callbacks only read atomics and dispatch asynchronously; they never
// acquire mu while a synchronous Win32 operation is waiting on the window thread.
func (a *App) SetWindowMode(mode WindowMode) (WindowMode, error) {
	a.modeMu.Lock()
	defer a.modeMu.Unlock()
	return a.setWindowMode(mode)
}
func (a *App) setWindowMode(mode WindowMode) (WindowMode, error) {
	a.mu.Lock()
	old := a.currentWindowModeLocked()
	language := a.settings.UILanguage
	if !validWindowMode(mode) {
		a.mu.Unlock()
		return old, errors.New(backendText(language, "Fenstermodus konnte nicht angewendet werden"))
	}
	if old == mode {
		a.mu.Unlock()
		return old, nil
	}
	hwnd := a.ensureWindowHandleLocked()
	if hwnd == 0 {
		a.mu.Unlock()
		return old, errors.New(backendText(language, "Fenstermodus konnte nicht angewendet werden"))
	}
	// Never use the iconic sentinel rectangle as a monitor or normal placement.
	if old != WindowModeTaskbar {
		if rect, ok := getWindowRectNative(hwnd); ok {
			if mon, ok := isRectOnAnyMonitor(rect); ok {
				a.lastVisibleMonitor = mon.DeviceName
			}
		}
	}
	mon, _ := resolveMonitorOrPrimary(a.lastVisibleMonitor)
	if old == WindowModeWindow {
		var wp windowPlacement
		wp.Length = uint32(unsafe.Sizeof(wp))
		if r, _, _ := procGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp))); r != 0 {
			a.savedPlacement = wp
		}
		if rect, ok := getWindowRectNative(hwnd); ok && !isWindowMinimizedNative(hwnd) {
			a.savedRect = rect
		}
		a.savedStyle = getWindowStyleNative(hwnd)
	}
	// Preserve background activation during the existing automatic mini rule.
	// User taskbar advancement already passed the foreground gate.
	activateMini := getForegroundWindowNative() == hwnd
	savedRect, savedStyle := a.savedRect, a.savedStyle
	mini, count := a.miniPlacementLocked(), a.lastMiniItemCount
	if mini.offset == nil {
		mini.monitor = mon.DeviceName
	}
	placement := a.savedPlacement
	a.mu.Unlock()
	// No Wails API is called under mu. Native activation does not enter this
	// geometry path; focus-only clicks preserve normal/maximized placement.
	inMiniModeAtomic.Store(mode == WindowModeMini)
	var err error
	switch mode {
	case WindowModeTaskbar:
		// Remove mini topmost even while iconic, preserving the shell button.
		procSetWindowPos.Call(hwnd, hwndNoTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
		procShowWindow.Call(hwnd, 6)
		if !isWindowMinimizedNative(hwnd) {
			err = errors.New(backendText(language, "Fenstermodus konnte nicht angewendet werden"))
		}
	case WindowModeMini:
		width, height := computeMiniLogicalSize(count)
		mini = applyMiniWindowBoundsNative(hwnd, mini, width, height, activateMini, old == WindowModeWindow)
		err = verifyWindowGeometryNative(hwnd, language)
	case WindowModeWindow:
		// Map the saved normal geometry to the last visible monitor before restoring.
		savedRect = fitWindowRect(savedRect, mon.WorkArea)
		normal := placement
		normalBounds := savedRect
		if normal.Length != 0 {
			if normal.ShowCmd != swShowMaximized {
				normal.ShowCmd = swShowNormal
			}
			normal.Flags &^= 2
			// WINDOWPLACEMENT uses workspace coordinates; fit normal bounds in
			// screen coordinates before converting to the destination workspace.
			rect := normal.RcNormalPosition
			if source, ok := isRectOnAnyMonitor(rect); ok {
				dx, dy := source.WorkArea.Left-source.MonitorArea.Left, source.WorkArea.Top-source.MonitorArea.Top
				rect.Left += dx
				rect.Right += dx
				rect.Top += dy
				rect.Bottom += dy
			}
			normalBounds = fitWindowRect(rect, mon.WorkArea)
			dx, dy := mon.WorkArea.Left-mon.MonitorArea.Left, mon.WorkArea.Top-mon.MonitorArea.Top
			normal.RcNormalPosition = winRect{
				Left: normalBounds.Left - dx, Top: normalBounds.Top - dy,
				Right: normalBounds.Right - dx, Bottom: normalBounds.Bottom - dy,
			}
		}
		switch {
		case old == WindowModeMini && !isWindowMinimizedNative(hwnd):
			err = expandMiniWindowNative(hwnd, savedStyle, normalBounds, mon.WorkArea, normal)
		case normal.Length == 0:
			savedRect = restoreNormalWindowBoundsNative(hwnd, savedStyle, savedRect)
		default:
			// Apply the frame while still iconic for the native taskbar animation.
			restoreNormalWindowBoundsNative(hwnd, savedStyle, savedRect, true)
			if result, _, placementErr := procSetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&normal))); result == 0 {
				err = placementErr
			} else {
				procSetForegroundWindow.Call(hwnd)
				updateTaskbarSystemMenu(hwnd, false)
			}
		}
		if err == nil {
			err = verifyWindowGeometryNative(hwnd, language)
		}
	}
	if err != nil {
		// A failed native transition restores a reachable normal surface; never claim
		// mini while showing the normal layout.
		inMiniModeAtomic.Store(false)
		restoreNormalWindowBoundsNative(hwnd, savedStyle, fitWindowRect(savedRect, mon.WorkArea))
		mode = WindowModeWindow
	}
	a.mu.Lock()
	a.windowMode = mode
	a.storeNativeWindowMode(mode)
	a.unfocusedSince = time.Time{}
	a.bootMinimized = false
	a.lastVisibleMonitor = mon.DeviceName
	if mode == WindowModeMini {
		a.storeMiniPlacementLocked(mini)
		a.lastVisibleMonitor = mini.monitor
		_ = a.saveSettingsLocked()
	}
	ctx := a.ctx
	revision := a.modeRevision.Load()
	a.mu.Unlock()
	if ctx != nil {
		runtime.EventsEmit(ctx, "window:mode-changed", mode, revision)
	}
	return mode, err
}

// Expand with the normal Wails frame from the first animation frame onwards.
// The final normal bounds are the last frame. For maximized windows WebView2
// uses the monitor work area, so maximize only after arriving at that client area.
func expandMiniWindowNative(hwnd, savedStyle uintptr, normalBounds, workArea winRect, normal windowPlacement) error {
	maximized := normal.Length != 0 && normal.ShowCmd == swShowMaximized
	target := normalBounds
	if maximized {
		target = workArea
	}

	applyNormalWindowStyleNative(hwnd, savedStyle, false)
	expandingMiniAtomic.Store(true)
	defer expandingMiniAtomic.Store(false)
	if !animateMiniTransitionNative(hwnd, target, swpFrameChanged) {
		if err := setTransitionWindowBoundsNative(hwnd, target, swpFrameChanged); err != nil {
			return err
		}
	}

	if maximized {
		if ok, _, err := procSetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&normal))); ok == 0 {
			return err
		}
	}
	procSetWindowPos.Call(hwnd, hwndNoTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
	procSetForegroundWindow.Call(hwnd)
	updateTaskbarSystemMenu(hwnd, false)
	return nil
}

// Animate the live HWND to its exact destination while keeping activation and Z order.
func animateMiniTransitionNative(hwnd uintptr, to winRect, firstFrameFlags uintptr) bool {
	from, ok := getWindowRectNative(hwnd)
	if !ok || from == to || isWindowMinimizedNative(hwnd) {
		return false
	}
	if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
		return false
	}
	const spiGetClientAreaAnimation = 0x1042
	var enabled int32
	if result, _, _ := procSystemParametersInfoW.Call(spiGetClientAreaAnimation, 0, uintptr(unsafe.Pointer(&enabled)), 0); result == 0 || enabled == 0 {
		return false
	}

	const duration = 160 * time.Millisecond
	start := time.Now()
	ticker := time.NewTicker(16 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		progress := float64(time.Since(start)) / float64(duration)
		if err := setTransitionWindowBoundsNative(hwnd, interpolateWindowRect(from, to, progress), firstFrameFlags); err != nil {
			return false
		}
		firstFrameFlags = 0
		if progress >= 1 {
			return true
		}
	}
	return false
}

func setTransitionWindowBoundsNative(hwnd uintptr, rect winRect, flags uintptr) error {
	// During expansion, early frames may be smaller than the normal track minimum.
	ok, _, err := procSetWindowPos.Call(hwnd, 0,
		uintptr(rect.Left), uintptr(rect.Top), uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top),
		flags|swpNoZOrder|swpNoActivate|swpNoSendChanging)
	if ok == 0 {
		return err
	}
	return nil
}

func interpolateWindowRect(from, to winRect, progress float64) winRect {
	t := min(1, max(0, progress))
	eased := t * t * (3 - 2*t)
	edge := func(start, end int32) int32 {
		return int32(math.Round(float64(start) + (float64(end)-float64(start))*eased))
	}
	return winRect{
		Left: edge(from.Left, to.Left), Top: edge(from.Top, to.Top),
		Right: edge(from.Right, to.Right), Bottom: edge(from.Bottom, to.Bottom),
	}
}

// Screen rectangles retain signed coordinates; a monitor left/above primary is valid.
func fitWindowRect(rect, work winRect) winRect {
	w, h := rect.Right-rect.Left, rect.Bottom-rect.Top
	if w <= 0 || h <= 0 {
		return defaultNormalWindowRect(work, 96)
	}
	if w > work.Right-work.Left {
		w = work.Right - work.Left
	}
	if h > work.Bottom-work.Top {
		h = work.Bottom - work.Top
	}
	x, y := rect.Left, rect.Top
	if x < work.Left {
		x = work.Left
	}
	if x+w > work.Right {
		x = work.Right - w
	}
	if y < work.Top {
		y = work.Top
	}
	if y+h > work.Bottom {
		y = work.Bottom - h
	}
	return winRect{Left: x, Top: y, Right: x + w, Bottom: y + h}
}
