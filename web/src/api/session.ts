// Session-loss detection (C22.4). Lives in src/api/ because it needs the network.
import { writable } from "svelte/store";

export type Banner = "none" | "expired" | "offline" | "connection";

export interface SessionDeps {
  /** Used for the confirmation probe only. */
  fetch?: (input: string, init: RequestInit) => Promise<Response>;
  isPlaying?: () => boolean;
  reload?: () => void;
  replace?: (url: string) => void;
  storage?: Pick<Storage, "getItem" | "setItem">;
  now?: () => number;
  onLine?: () => boolean;
  sleep?: (ms: number) => Promise<void>;
}

/** The user is ending the session on purpose. */
interface Ending {
  /** A loss seen before the request was answered: the `deviceEnded` it came with. */
  lost?: boolean;
  /** The way out, once the session has ended. */
  leave?: () => void;
}

const RELOADS_KEY = "mm:auth-reloads";
const GUARD_RECENT_MS = 30_000;
const GUARD_WINDOW_MS = 10 * 60_000;
const GUARD_MAX = 3;
const RETRY_DELAY_MS = 1000;
const DEVICE_ENDED_URL = "/start?expired=1";

export const IDEMPOTENT = new Set(["GET", "HEAD", "PUT"]);

export function createSession(deps: SessionDeps = {}) {
  const banner = writable<Banner>("none");
  const cfg = { ...deps };
  const now = () => (cfg.now ?? Date.now)();
  const storage = () =>
    cfg.storage ?? (typeof sessionStorage === "undefined" ? undefined : sessionStorage);

  function readReloads(): number[] {
    try {
      const v: unknown = JSON.parse(storage()?.getItem(RELOADS_KEY) ?? "[]");
      return Array.isArray(v) ? v.filter((x): x is number => typeof x === "number") : [];
    } catch {
      return [];
    }
  }

  let ending: Ending | null = null;

  /**
   * Authentication is confirmed lost: banner while the player is in use (playing, tap-to-continue, loaded or queued), else
   * leave for the expired start page when the server says this device's session ended, else reload (loop-guarded).
   */
  function confirmed(deviceEnded = false) {
    if (ending) {
      // Expected. A reload would replace the pending navigation away and strand the user on this page, signed out.
      ending.lost = deviceEnded;
      ending.leave?.();
      return;
    }
    if (cfg.isPlaying?.()) {
      banner.set("expired");
      return;
    }
    if (deviceEnded) {
      // Not a reload: a /human/ page never reads the device cookie, so it would come back and be refused again.
      (cfg.replace ?? ((u: string) => location.replace(u)))(DEVICE_ENDED_URL);
      return;
    }
    const t = now();
    const all = readReloads().filter((x) => t - x < GUARD_WINDOW_MS);
    if (all.some((x) => t - x < GUARD_RECENT_MS) || all.length >= GUARD_MAX) {
      banner.set("expired");
      return;
    }
    try {
      storage()?.setItem(RELOADS_KEY, JSON.stringify([...all, t]));
    } catch {
      /* storage unavailable: fall back to the banner rather than risk a loop */
      banner.set("expired");
      return;
    }
    (cfg.reload ?? (() => location.reload()))();
  }

  /**
   * Ends the session on purpose: `request` revokes it (true when done), then `leave` navigates away. A refused background
   * call cannot send the page elsewhere meanwhile; when the request fails, a loss seen during it is handled as usual.
   */
  async function end(request: () => Promise<boolean>, leave: () => void): Promise<boolean> {
    const e: Ending = {};
    ending = e;
    let done = false;
    try {
      done = await request();
    } finally {
      if (!done) {
        ending = null;
        if (e.lost !== undefined) confirmed(e.lost);
      }
    }
    if (done) {
      e.leave = leave;
      leave();
    }
    return done;
  }

  /** Confirmation probe after repeated network failures. Returns true when auth is lost. */
  async function probe(): Promise<boolean> {
    const f = cfg.fetch ?? ((input, init) => globalThis.fetch(input, init));
    try {
      const r = await f("/api/ping", { redirect: "manual", cache: "no-store", credentials: "same-origin" });
      return r.status === 401 || r.type === "opaqueredirect";
    } catch {
      return false;
    }
  }

  /** A second network failure for a request (after the optional retry). */
  async function networkFailure() {
    if (cfg.onLine ? !cfg.onLine() : typeof navigator !== "undefined" && navigator.onLine === false) {
      banner.set("offline");
      return;
    }
    if (await probe()) confirmed();
    else banner.set("connection");
  }

  const sleep = (ms: number) => (cfg.sleep ?? ((m) => new Promise<void>((r) => setTimeout(r, m))))(ms);

  return {
    banner,
    confirmed,
    end,
    networkFailure,
    retryDelay: () => sleep(RETRY_DELAY_MS),
    /** Clears a transient notice after a successful response. */
    ok() {
      banner.update((b) => (b === "offline" || b === "connection" ? "none" : b));
    },
    configure(d: SessionDeps) {
      Object.assign(cfg, d);
    },
  };
}

export type Session = ReturnType<typeof createSession>;
export const session = createSession();
