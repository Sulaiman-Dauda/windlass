import { useEffect, useState } from "react";

/**
 * How long a view holds its body for a read whose answer sits above that
 * body. Most answer well inside it, so the body draws once with the answer
 * in place; a slow one no longer keeps the whole view blank.
 */
const BRIEF_WAIT_MS = 1000;

/**
 * The window for one key: when its read was first seen pending, if it has
 * been, and whether the window has run out.
 */
export interface BriefWaitState {
  key: string;
  start: number | null;
  over: boolean;
}

/**
 * The decision behind useBriefWait, kept free of React so it can be tested.
 * The window starts the first time the read is seen pending for this key
 * and lasts `ms`; once it has run out, or been marked over, the view never
 * holds again for that key. A new key starts a new window. Returns the same
 * state object when nothing changed.
 */
export function briefWait(
  state: BriefWaitState,
  key: string,
  pending: boolean,
  now: number,
  ms: number,
): { state: BriefWaitState; holds: boolean } {
  const s: BriefWaitState = state.key === key ? state : { key, start: null, over: false };
  if (!pending || s.over) return { state: s, holds: false };
  if (s.start === null) return { state: { key, start: now, over: false }, holds: ms > 0 };
  return { state: s, holds: now - s.start < ms };
}

/** Marks the window for `key` over, so it releases whatever a clock says. */
export function expire(state: BriefWaitState, key: string): BriefWaitState {
  return state.key === key && !state.over ? { ...state, over: true } : state;
}

/**
 * True while `pending` and less than `ms` has passed since the read was
 * first seen pending for `key` (the project name on a project tab, empty on
 * a page of its own). Once the time is up it stays false for that key, so
 * the view draws its body and the late read fills a reserved space of its
 * own; a new key, such as moving to another project, starts a new window.
 */
export function useBriefWait(pending: boolean, key = "", ms = BRIEF_WAIT_MS): boolean {
  const [state, setState] = useState<BriefWaitState>({ key, start: null, over: false });
  // performance.now() only moves forward; the wall clock can step back.
  const next = briefWait(state, key, pending, performance.now(), ms);
  if (next.state !== state) setState(next.state);
  const start = next.holds ? next.state.start : null;
  useEffect(() => {
    if (start === null) return;
    // The timer ends the window itself, so a timer that fires a little
    // early by any clock still lets the view draw.
    const left = Math.max(0, start + ms - performance.now());
    const timer = setTimeout(() => setState((s) => expire(s, key)), left);
    return () => clearTimeout(timer);
  }, [start, key, ms]);
  return next.holds;
}
