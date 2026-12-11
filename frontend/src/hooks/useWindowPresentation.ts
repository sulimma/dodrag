import { useLayoutEffect } from 'react';
import { eventBridge } from '../bridge/eventBridge';

// Hide only the initial, unloaded surface. Resizes and mode changes must never
// blank an already visible WebView or wait for a quiet viewport to show it again.
export function useWindowPresentation(ready: boolean): void {
  useLayoutEffect(() => {
    if (!ready) return;
    let disposed = false;
    const reveal = () => {
      if (!disposed) {
        const root = document.getElementById('root');
        if (root) delete root.dataset.windowSettling;
      }
    };
    if (document.fonts) void document.fonts.ready.then(reveal);
    else reveal();
    return () => { disposed = true; };
  }, [ready]);
}

// A DOM commit is not a WebView2 presentation fence. Give a visible WebView a
// complete paint opportunity before changing native geometry (including normal
// content before iconifying mini). Hidden/occluded WebViews may suspend RAF:
// visibility loss and a bounded watchdog guarantee that restore still advances.
// The watchdog is a liveness fallback, not a viewport-settling delay. Resolves
// true only when two frames were actually observed.
export function allowWindowPaint(watchdogMs = 100): Promise<boolean> {
  if (document.visibilityState === 'hidden') return Promise.resolve(false);
  return new Promise(resolve => {
    let frame = 0;
    let finished = false;
    const finish = (painted: boolean) => {
      if (finished) return;
      finished = true;
      cancelAnimationFrame(frame);
      clearTimeout(watchdog);
      document.removeEventListener('visibilitychange', onVisibility);
      resolve(painted);
    };
    const onVisibility = () => { if (document.visibilityState === 'hidden') finish(false); };
    const watchdog = setTimeout(() => finish(false), watchdogMs);
    document.addEventListener('visibilitychange', onVisibility);
    frame = requestAnimationFrame(() => { frame = requestAnimationFrame(() => finish(true)); });
  });
}

// Bounded waits within the native restore timeout (800 ms in window_preview_windows.go).
// The first full layout of a long list can exceed the regular paint watchdog.
const restoreViewportWaitMs = 250;
const restorePaintWaitMs = 450;

// Restore from mini: Windows resizes the cloaked WebView behind a compositor
// preview whose motion has already started. Commit the destination layout only
// at the final viewport, so it is laid out once, then report the paint so the
// preview switches to the live surface. A host that reports a slightly different
// size never blocks the transition beyond the viewport wait. The native side may
// ask again for the same restore after uncloaking; the commit is then a no-op
// and only the paint is reported. The returned cancel function releases the
// native side if the restore ends first.
export function prepareRestoredSurface(token: string, width: number, height: number, commit: () => void): () => void {
  let waiting = true;
  const stop = () => {
    waiting = false;
    clearTimeout(timer);
    window.removeEventListener('resize', check);
  };
  const finish = () => {
    if (!waiting) return;
    stop();
    commit();
    void allowWindowPaint(restorePaintWaitMs).then(painted => eventBridge.confirmRestorePaint(token, painted));
  };
  const check = () => {
    // A hidden WebView neither paints nor reliably resizes; the native side then
    // asks again once the window is revealed behind its preview.
    if (document.visibilityState === 'hidden') return finish();
    const ratio = window.devicePixelRatio || 1;
    if (Math.abs(window.innerWidth - width / ratio) <= 2 && Math.abs(window.innerHeight - height / ratio) <= 2) finish();
  };
  const timer = setTimeout(finish, restoreViewportWaitMs);
  window.addEventListener('resize', check);
  check();
  return () => {
    if (!waiting) return;
    stop();
    eventBridge.confirmRestorePaint(token, false);
  };
}
