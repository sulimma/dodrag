package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	wails "github.com/wailsapp/wails/v2/pkg/runtime"
)

// Restoring the compact window is no Windows state change, so DWM offers no
// built-in transition for it (unlike a restore from the taskbar). This file
// imitates one: the real window is resized exactly once while cloaked, and a
// topmost overlay grows from the compact to the final bounds. Resizing the
// WebView on every frame instead lets its renderer fall behind the native frame
// and shows intermediate layouts.
//
// Timeline:
//  1. Capture the compact window into a bitmap shown by the overlay, cloak the
//     window and apply the final bounds.
//  2. Ask the frontend to commit and paint the destination layout and start the
//     motion at once with the scaled snapshot; the click never waits for React.
//  3. Only after the frontend observed real frames of a visible document does a
//     DWM thumbnail of the live window cover the snapshot, 1:1 at its visible
//     bounds at the end of the motion.
//  4. WebView2 may stop rendering while its window is cloaked. Then the overlay
//     keeps the snapshot at the final bounds, the window is uncloaked beneath it,
//     and the live thumbnail appears only after a second, now observable paint.
//     Any late layout work happens behind the overlay instead of on screen.
//
// Constraints found in manual tests: DWMWA_FREEZE_REPRESENTATION is rejected for
// this window, so the compact image is an own snapshot instead of a frozen
// thumbnail. An overlay without a redirection surface (WS_EX_NOREDIRECTIONBITMAP)
// shows no thumbnail, so the overlay is a normal popup that grows each frame.

var (
	dwmapi                           = syscall.NewLazyDLL("dwmapi.dll")
	procDwmRegisterThumbnail         = dwmapi.NewProc("DwmRegisterThumbnail")
	procDwmUpdateThumbnailProperties = dwmapi.NewProc("DwmUpdateThumbnailProperties")
	procDwmUnregisterThumbnail       = dwmapi.NewProc("DwmUnregisterThumbnail")
	procDwmSetWindowAttribute        = dwmapi.NewProc("DwmSetWindowAttribute")
	procDwmGetWindowAttribute        = dwmapi.NewProc("DwmGetWindowAttribute")
	procDwmFlush                     = dwmapi.NewProc("DwmFlush")
	procCreateWindowExW              = user32.NewProc("CreateWindowExW")
	procDestroyWindow                = user32.NewProc("DestroyWindow")
	procGetClientRect                = user32.NewProc("GetClientRect")
	procPeekMessageW                 = user32.NewProc("PeekMessageW")
	procDispatchMessageW             = user32.NewProc("DispatchMessageW")
	procSendMessageW                 = user32.NewProc("SendMessageW")
	procInvalidateRect               = user32.NewProc("InvalidateRect")
	procUpdateWindow                 = user32.NewProc("UpdateWindow")
	procGetDC                        = user32.NewProc("GetDC")
	procReleaseDC                    = user32.NewProc("ReleaseDC")
	procPrintWindow                  = user32.NewProc("PrintWindow")
	gdi32                            = syscall.NewLazyDLL("gdi32.dll")
	procCreateCompatibleDC           = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap       = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject                 = gdi32.NewProc("SelectObject")
	procDeleteDC                     = gdi32.NewProc("DeleteDC")
	procDeleteObject                 = gdi32.NewProc("DeleteObject")
)

const (
	dwmTnpRectDestination    = 0x1
	dwmTnpRectSource         = 0x2
	dwmTnpVisible            = 0x8
	dwmwaExtendedFrameBounds = 9
	dwmwaCloak               = 13

	wsExTopmost      = 0x00000008
	wsExTransparent  = 0x00000020
	wsExToolWindow   = 0x00000080
	wsExNoActivate   = 0x08000000
	swShowNoActivate = 4
	pmRemove         = 1

	ssBitmap            = 0x0E
	ssRealSizeControl   = 0x40
	stmSetImage         = 0x0172
	imageBitmap         = 0
	pwRenderFullContent = 2

	// Close to the shell's restore animation; the ease-out front-loads motion so
	// the first frames visibly answer the click.
	restorePreviewDuration = 220 * time.Millisecond
	// Upper bounds for the frontend paint reports, counted from each request.
	restorePaintTimeout   = 800 * time.Millisecond
	revealedPaintTimeout  = 600 * time.Millisecond
	previewMessageTimeout = 8 * time.Millisecond
)

type thumbnailProperties struct {
	Flags               uint32
	Destination, Source winRect
	Opacity             byte
	// dwmapi.h packs both BOOLs at byte alignment immediately after opacity.
	Visible, ClientOnly [4]byte
}

type restorePreview struct {
	hwnd, overlay, thumbnail, snapshot uintptr
	// Visible bounds relative to the window rectangle, so the final frame maps
	// the live surface 1:1 without invisible resize borders.
	source        winRect
	live, cloaked bool
}

type restorePaintReport struct {
	painted    bool
	visibility string
	after      time.Duration
}

// observed reports a paint the thumbnail can show: real frames of a visible page.
func (r *restorePaintReport) observed() bool {
	return r != nil && r.painted && r.visibility == "visible"
}

// restoreWithPreview runs restore behind a compositor transition. Without an
// interactive frontend, animations or DWM support it restores directly.
func restoreWithPreview(ctx context.Context, editorReady bool, hwnd uintptr, restore func() error) error {
	from, ok := getWindowRectNative(hwnd)
	switch {
	case !ok:
		return restoreWithoutPreview("no-window-rect", restore)
	case ctx == nil:
		return restoreWithoutPreview("no-context", restore)
	case !editorReady:
		return restoreWithoutPreview("editor-not-ready", restore)
	case !windowAnimationsEnabled():
		return restoreWithoutPreview("animations-off", restore)
	}
	// The overlay and thumbnail belong to this thread until they are destroyed.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	preview, reason := openRestorePreview(hwnd, from)
	if preview == nil {
		return restoreWithoutPreview(reason, restore)
	}
	defer preview.close()
	if !preview.setCloak(true) {
		return restoreWithoutPreview("cloak", restore)
	}
	logRestorePreview("started")
	if err := restore(); err != nil {
		return err
	}
	// Activate before the frontend paints so focus styling is part of that frame
	// instead of changing after the handoff.
	procSetForegroundWindow.Call(hwnd)
	to, ok := preview.measureSource()
	if !ok {
		return nil
	}

	first := requestRestorePaint(ctx, hwnd)
	defer first.cancel()
	animateWindowFrames(from, to, restorePreviewDuration, easeOutCubic, func(rect winRect) bool {
		if first.poll().observed() {
			preview.showLive()
		}
		return preview.draw(rect)
	})
	report := first.wait(ctx, restorePaintTimeout)
	logRestorePaint("cloaked", report)
	if !report.observed() {
		// Let the WebView render visibly, still covered by the snapshot.
		preview.reveal()
		second := requestRestorePaint(ctx, hwnd)
		report = second.wait(ctx, revealedPaintTimeout)
		second.cancel()
		logRestorePaint("revealed", report)
	}
	preview.showLive()
	preview.draw(to)
	waitForComposition()
	return nil
}

// openRestorePreview returns the preview, or nil and the reason it failed.
func openRestorePreview(hwnd uintptr, from winRect) (*restorePreview, string) {
	snapshot := captureWindowNative(hwnd, from.Right-from.Left, from.Bottom-from.Top)
	if snapshot == 0 {
		return nil, "snapshot"
	}
	class, _ := syscall.UTF16PtrFromString("STATIC")
	overlay, _, createErr := procCreateWindowExW.Call(wsExToolWindow|wsExNoActivate|wsExTopmost|wsExTransparent,
		uintptr(unsafe.Pointer(class)), 0, wsPopup|ssBitmap|ssRealSizeControl,
		uintptr(from.Left), uintptr(from.Top), uintptr(from.Right-from.Left), uintptr(from.Bottom-from.Top), 0, 0, 0, 0)
	if overlay == 0 {
		procDeleteObject.Call(snapshot)
		return nil, fmt.Sprintf("create-overlay(%v)", createErr)
	}
	p := &restorePreview{hwnd: hwnd, overlay: overlay, snapshot: snapshot}
	procSendMessageW.Call(overlay, stmSetImage, imageBitmap, snapshot)
	if hr, _, _ := procDwmRegisterThumbnail.Call(overlay, hwnd, uintptr(unsafe.Pointer(&p.thumbnail))); int32(hr) < 0 {
		p.thumbnail = 0
		p.close()
		return nil, fmt.Sprintf("register-thumbnail(%#x)", uint32(hr))
	}
	if !p.draw(from) {
		p.close()
		return nil, "draw-thumbnail"
	}
	procShowWindow.Call(overlay, swShowNoActivate)
	procUpdateWindow.Call(overlay)
	waitForComposition()
	return p, ""
}

// captureWindowNative copies the window's current image, including WebView2
// content, into a bitmap the caller must delete.
func captureWindowNative(hwnd uintptr, width, height int32) uintptr {
	if width <= 0 || height <= 0 {
		return 0
	}
	screen, _, _ := procGetDC.Call(0)
	if screen == 0 {
		return 0
	}
	defer procReleaseDC.Call(0, screen)
	memory, _, _ := procCreateCompatibleDC.Call(screen)
	if memory == 0 {
		return 0
	}
	defer procDeleteDC.Call(memory)
	bitmap, _, _ := procCreateCompatibleBitmap.Call(screen, uintptr(width), uintptr(height))
	if bitmap == 0 {
		return 0
	}
	previous, _, _ := procSelectObject.Call(memory, bitmap)
	printed, _, _ := procPrintWindow.Call(hwnd, memory, pwRenderFullContent)
	procSelectObject.Call(memory, previous)
	if printed == 0 {
		procDeleteObject.Call(bitmap)
		return 0
	}
	return bitmap
}

// measureSource returns the visible destination bounds and records them as the
// thumbnail source region.
func (p *restorePreview) measureSource() (winRect, bool) {
	window, ok := getWindowRectNative(p.hwnd)
	if !ok {
		return winRect{}, false
	}
	visible := window
	var frame winRect
	if hr, _, _ := procDwmGetWindowAttribute.Call(p.hwnd, dwmwaExtendedFrameBounds, uintptr(unsafe.Pointer(&frame)), unsafe.Sizeof(frame)); int32(hr) >= 0 && frame.Right > frame.Left && frame.Bottom > frame.Top {
		visible = frame
	}
	p.source = winRect{Left: visible.Left - window.Left, Top: visible.Top - window.Top,
		Right: visible.Right - window.Left, Bottom: visible.Bottom - window.Top}
	return visible, true
}

// showLive covers the snapshot with the live window from the next frame on.
func (p *restorePreview) showLive() { p.live = true }

// reveal uncloaks the real window beneath the overlay, which must already cover
// the final bounds.
func (p *restorePreview) reveal() {
	if p.cloaked && p.setCloak(false) {
		waitForComposition()
	}
}

// draw places the overlay and fills it with the scaled snapshot or, once live,
// the thumbnail. The thumbnail grows first: until the window follows, DWM clips
// it, so no unpainted overlay edge is composed between the two updates.
func (p *restorePreview) draw(rect winRect) bool {
	props := thumbnailProperties{Flags: dwmTnpRectDestination | dwmTnpVisible,
		Destination: winRect{Right: rect.Right - rect.Left, Bottom: rect.Bottom - rect.Top}}
	if p.live {
		props.Visible = [4]byte{1}
		if p.source.Right > p.source.Left {
			props.Flags |= dwmTnpRectSource
			props.Source = p.source
		}
	}
	hr, _, _ := procDwmUpdateThumbnailProperties.Call(p.thumbnail, uintptr(unsafe.Pointer(&props)))
	if int32(hr) < 0 || setTransitionWindowBoundsNative(p.overlay, rect, 0) != nil {
		return false
	}
	if !p.live {
		// The static control stretches its bitmap on paint; paint synchronously.
		procInvalidateRect.Call(p.overlay, 0, 0)
		procUpdateWindow.Call(p.overlay)
	}
	pumpPreviewMessages()
	return true
}

// close reveals the real window beneath the identical overlay frame before the
// overlay disappears, so no composition pass shows neither of them.
func (p *restorePreview) close() {
	p.reveal()
	if p.thumbnail != 0 {
		procDwmUnregisterThumbnail.Call(p.thumbnail)
	}
	procDestroyWindow.Call(p.overlay)
	procDeleteObject.Call(p.snapshot)
	waitForComposition()
}

func (p *restorePreview) setCloak(cloaked bool) bool {
	value := int32(0)
	if cloaked {
		value = 1
	}
	hr, _, _ := procDwmSetWindowAttribute.Call(p.hwnd, dwmwaCloak, uintptr(unsafe.Pointer(&value)), unsafe.Sizeof(value))
	if int32(hr) < 0 {
		return false
	}
	p.cloaked = cloaked
	return true
}

type restorePaintRequest struct {
	replies <-chan restorePaintReport
	cancel  func()
	report  *restorePaintReport
	started time.Time
}

// requestRestorePaint asks the frontend to commit the destination layout at the
// current client size and to report its next paint.
func requestRestorePaint(ctx context.Context, hwnd uintptr) *restorePaintRequest {
	var client winRect
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&client)))
	token := "window:restore-painted:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	replies := make(chan restorePaintReport, 1)
	request := &restorePaintRequest{replies: replies, started: time.Now()}
	request.cancel = wails.EventsOn(ctx, token, func(data ...interface{}) {
		report := restorePaintReport{painted: true, after: time.Since(request.started)}
		if len(data) > 0 {
			if value, ok := data[0].(bool); ok {
				report.painted = value
			}
		}
		if len(data) > 1 {
			report.visibility, _ = data[1].(string)
		}
		select {
		case replies <- report:
		default:
		}
	})
	wails.EventsEmit(ctx, "window:restore-paint", token, client.Right, client.Bottom)
	return request
}

func (r *restorePaintRequest) poll() *restorePaintReport {
	if r.report == nil {
		select {
		case report := <-r.replies:
			r.report = &report
		default:
		}
	}
	return r.report
}

// wait returns the report, or nil after the timeout counted from the request.
func (r *restorePaintRequest) wait(ctx context.Context, timeout time.Duration) *restorePaintReport {
	deadline := r.started.Add(timeout)
	for r.poll() == nil && time.Now().Before(deadline) && ctx.Err() == nil {
		pumpPreviewMessages()
		select {
		case report := <-r.replies:
			r.report = &report
		case <-time.After(previewMessageTimeout):
		}
	}
	return r.report
}

func restoreWithoutPreview(reason string, restore func() error) error {
	logRestorePreview("skipped reason=" + reason)
	return restore()
}

func logRestorePreview(detail string) {
	if nativeWindowDiagnostics {
		fmt.Fprintf(os.Stderr, "restore-preview time=%s %s\n", time.Now().Format(time.RFC3339Nano), detail)
	}
}

func logRestorePaint(phase string, report *restorePaintReport) {
	if !nativeWindowDiagnostics {
		return
	}
	now := time.Now().Format(time.RFC3339Nano)
	if report == nil {
		fmt.Fprintf(os.Stderr, "restore-preview time=%s phase=%s paint=timeout\n", now, phase)
		return
	}
	fmt.Fprintf(os.Stderr, "restore-preview time=%s phase=%s paint=%t visibility=%s after=%s\n", now, phase, report.painted, report.visibility, report.after)
}

// The overlay thread has no message loop; answer sent messages such as hit tests
// so input elsewhere is not held while the transition runs.
func pumpPreviewMessages() {
	var msg [64]byte
	for {
		if r, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, pmRemove); r == 0 {
			return
		}
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// waitForComposition blocks until DWM has composed the next frame, which paces
// animations at the display refresh rate. A fixed timer drifts against vsync and
// caps high refresh rates at 60 frames per second.
func waitForComposition() {
	start := time.Now()
	if hr, _, _ := procDwmFlush.Call(); int32(hr) < 0 {
		time.Sleep(8 * time.Millisecond)
	} else if time.Since(start) < 500*time.Microsecond {
		// Nothing pending to compose; avoid spinning without dropping a frame.
		time.Sleep(time.Millisecond)
	}
}
