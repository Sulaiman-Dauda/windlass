import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { briefWait, expire, useBriefWait, type BriefWaitState } from "./useBriefWait";

// The hook uses only useState and useEffect. This stands in for React with
// one mounted component: a state set outside a render draws it again, a set
// during a render draws it once more before effects run, and effects run
// after the render when their dependencies change. No DOM.
const r = vi.hoisted(() => ({
  slots: [] as unknown[],
  slot: 0,
  effects: [] as { deps: unknown[]; cleanup?: void | (() => void) }[],
  effect: 0,
  queued: [] as (() => void)[],
  rendering: false,
  dirty: false,
  props: { pending: false, key: "" },
  held: false,
  draw: () => {},
}));
vi.mock("react", () => ({
  useState: (init: unknown) => {
    const i = r.slot++;
    if (!(i in r.slots)) r.slots[i] = typeof init === "function" ? (init as () => unknown)() : init;
    const set = (v: unknown) => {
      const was = r.slots[i];
      r.slots[i] = typeof v === "function" ? (v as (p: unknown) => unknown)(was) : v;
      if (Object.is(was, r.slots[i])) return;
      if (r.rendering) r.dirty = true;
      else r.draw();
    };
    return [r.slots[i], set];
  },
  useEffect: (fn: () => void | (() => void), deps: unknown[]) => {
    const i = r.effect++;
    const prev = r.effects[i];
    if (prev && deps.every((d, j) => Object.is(d, prev.deps[j]))) return;
    r.queued.push(() => {
      if (prev && typeof prev.cleanup === "function") prev.cleanup();
      r.effects[i] = { deps, cleanup: fn() };
    });
  },
}));

r.draw = () => {
  let passes = 0;
  do {
    if (++passes > 20) throw new Error("render loop");
    r.dirty = false;
    r.rendering = true;
    r.slot = 0;
    r.effect = 0;
    r.queued = [];
    r.held = useBriefWait(r.props.pending, r.props.key);
    r.rendering = false;
  } while (r.dirty);
  for (const run of r.queued) run();
};

/** Mounts the hook, or draws it again with new props as a parent would. */
function show(pending: boolean, key = ""): boolean {
  r.props = { pending, key };
  r.draw();
  return r.held;
}

/** Unmounts: runs every effect's cleanup, as React does. */
function unmount() {
  for (const e of r.effects) if (e && typeof e.cleanup === "function") e.cleanup();
  r.effects = [];
}

describe("briefWait", () => {
  const fresh: BriefWaitState = { key: "", start: null, over: false };

  it("holds a pending read under the window and releases it at the end", () => {
    const a = briefWait(fresh, "", true, 0, 1000);
    expect(a.holds).toBe(true);
    expect(briefWait(a.state, "", true, 999, 1000).holds).toBe(true);
    expect(briefWait(a.state, "", true, 1000, 1000).holds).toBe(false);
  });

  it("stays released for the same key", () => {
    const a = briefWait(fresh, "", true, 0, 1000).state;
    expect(briefWait(a, "", false, 1500, 1000).holds).toBe(false);
    expect(briefWait(a, "", true, 60_000, 1000).holds).toBe(false);
  });

  it("releases once the window is marked over, whatever the clock says", () => {
    const a = briefWait(fresh, "", true, 1000, 1000).state;
    expect(briefWait(expire(a, ""), "", true, 995, 1000).holds).toBe(false);
  });

  it("never holds a read that is not pending", () => {
    expect(briefWait(fresh, "", false, 0, 1000).holds).toBe(false);
    expect(briefWait(fresh, "", false, 0, 1000).state).toBe(fresh);
  });

  it("starts a new window for a new key", () => {
    const old: BriefWaitState = { key: "shop", start: 0, over: true };
    const a = briefWait(old, "blog", true, 5000, 1000);
    expect(a.holds).toBe(true);
    expect(a.state).toEqual({ key: "blog", start: 5000, over: false });
    expect(expire(a.state, "shop")).toBe(a.state);
  });
});

describe("useBriefWait", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date", "performance"] });
    r.slots = [];
    r.effects = [];
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it("holds a pending read for one second, then draws the view by itself", () => {
    expect(show(true)).toBe(true);
    vi.advanceTimersByTime(999);
    expect(r.held).toBe(true);
    vi.advanceTimersByTime(1);
    expect(r.held).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
    expect(show(true)).toBe(false);
  });

  it("lets go when the timer fires, even if the clock it reads is behind", () => {
    expect(show(true)).toBe(true);
    vi.advanceTimersByTime(500);
    const now = performance.now.bind(performance);
    vi.spyOn(performance, "now").mockImplementation(() => now() - 5);
    vi.advanceTimersByTime(500);
    expect(r.held).toBe(false);
  });

  it("leaves no timer behind on unmount", () => {
    expect(show(true)).toBe(true);
    expect(vi.getTimerCount()).toBe(1);
    unmount();
    expect(vi.getTimerCount()).toBe(0);
  });

  it("swaps the timer when the key changes", () => {
    expect(show(true, "shop")).toBe(true);
    expect(show(true, "blog")).toBe(true);
    expect(vi.getTimerCount()).toBe(1);
    vi.advanceTimersByTime(1000);
    expect(r.held).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("never holds when the read has answered", () => {
    expect(show(false)).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("gives another project its own second", () => {
    expect(show(true, "shop")).toBe(true);
    vi.advanceTimersByTime(1000);
    expect(r.held).toBe(false);
    expect(show(true, "blog")).toBe(true);
    vi.advanceTimersByTime(1000);
    expect(r.held).toBe(false);
  });
});
