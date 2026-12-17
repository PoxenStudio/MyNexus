import { onBeforeUnmount } from "vue";

export interface UsePollingOptions {
  intervalMs?: number;
  onError?: (err: unknown) => void;
}

/** 串行定时轮询，在页面隐藏时暂停并在恢复可见时立即继续，卸载时自动清理。 */
export function usePolling(task: () => Promise<void> | void, options: UsePollingOptions = {}) {
  const intervalMs = options.intervalMs ?? 2000;
  let active = false;
  let inFlight = false;
  let timer: ReturnType<typeof setTimeout> | null = null;
  let listening = false;

  function clearTimer() {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
  }

  function scheduleNext() {
    if (!active || (typeof document !== "undefined" && document.hidden)) return;
    clearTimer();
    timer = setTimeout(() => {
      void tick();
    }, intervalMs);
  }

  async function tick() {
    if (!active || inFlight) return;
    if (typeof document !== "undefined" && document.hidden) return;
    inFlight = true;
    try {
      await task();
    } catch (err) {
      options.onError?.(err);
    } finally {
      inFlight = false;
      scheduleNext();
    }
  }

  function onVisibilityChange() {
    if (!active || typeof document === "undefined") return;
    if (document.hidden) {
      clearTimer();
    } else {
      void tick();
    }
  }

  function start(immediate = true) {
    if (active) return;
    active = true;
    if (!listening && typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVisibilityChange);
      listening = true;
    }
    if (immediate) {
      void tick();
    } else {
      scheduleNext();
    }
  }

  function stop() {
    active = false;
    clearTimer();
    if (listening && typeof document !== "undefined") {
      document.removeEventListener("visibilitychange", onVisibilityChange);
      listening = false;
    }
  }

  onBeforeUnmount(stop);

  return {
    start,
    stop,
    isActive: () => active,
  };
}
