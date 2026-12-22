import { describe, expect, test } from "bun:test";
import {
  FAST_PENDING_REFETCH,
  PENDING_REFETCH_MS,
  acceptProposalRequest,
  dismissProposalRequest,
  eventText,
  followPending,
  orderTakes,
  pendingDelay,
  pinAction,
  rebaseSongEdit,
  selectForDuel,
  songActionsKey,
  songEditPatch,
  startSongEdit,
  tempoText,
  type TakeLike,
} from "./songView";

const take = (id: string, recorded_at: string, over: Partial<TakeLike> = {}): TakeLike => ({ id, recorded_at, is_pick: false, pinned: false, status: "draft", ...over });

describe("orderTakes", () => {
  test("pick first, then recorded_at descending as instants, then id descending", () => {
    const takes = [
      take("a", "2026-01-01T10:00:00Z"),
      take("b", "2026-01-01T10:00:00.250Z"),
      take("c", "2026-01-01T10:00:00.250Z"),
      take("p", "2025-01-01T00:00:00.000Z", { is_pick: true }),
      take("d", "2026-02-01T00:00:00.000Z"),
    ];
    expect(orderTakes(takes).map((t) => t.id)).toEqual(["p", "d", "c", "b", "a"]);
  });
  test("does not mutate its input and mixes 20- and 24-character timestamps correctly", () => {
    const takes = [take("x", "2026-01-01T10:00:00Z"), take("y", "2026-01-01T10:00:00.000Z")];
    const copy = [...takes];
    expect(orderTakes(takes).map((t) => t.id)).toEqual(["y", "x"]);
    expect(takes).toEqual(copy);
  });
});

describe("selectForDuel", () => {
  test("toggles on and off", () => {
    expect(selectForDuel([], "a")).toEqual(["a"]);
    expect(selectForDuel(["a"], "b")).toEqual(["a", "b"]);
    expect(selectForDuel(["a", "b"], "a")).toEqual(["b"]);
  });
  test("exactly two: a third replaces the oldest", () => {
    expect(selectForDuel(["a", "b"], "c")).toEqual(["b", "c"]);
    expect(selectForDuel(selectForDuel(["a", "b"], "c"), "d")).toEqual(["c", "d"]);
  });
});

describe("pendingDelay", () => {
  /** When each refetch of a page starts, in ms, if the server answers `pending` until `settledAt`. */
  function refetches(settledAt: number, limit?: number): number[] {
    const at: number[] = [];
    let now = 0;
    for (;;) {
      const wait = pendingDelay(now < settledAt, at.length, limit);
      if (wait === null) return at;
      now += wait;
      at.push(now);
    }
  }

  test("a page that is not pending is not refetched", () => {
    expect(refetches(0)).toEqual([]);
  });
  test("a quick settle is seen within 1.5 s", () => {
    expect(refetches(1000)).toEqual([1500]);
    expect(refetches(4000)).toEqual([1500, 3000, 4500]);
  });
  test("a slow settle is followed to its end, 5 s apart", () => {
    expect(refetches(12_000)).toEqual([1500, 3000, 4500, 9500, 14_500]);
    expect(refetches(5 * 60_000).at(-1)).toBeGreaterThanOrEqual(5 * 60_000);
  });
  test("a stuck queue is given up after about 15 minutes", () => {
    const end = refetches(Infinity).at(-1) ?? 0;
    expect(end).toBeGreaterThan(14 * 60_000);
    expect(end).toBeLessThanOrEqual(15 * 60_000);
  });
  test("a page can stop after the quick refetches", () => {
    expect(refetches(Infinity, FAST_PENDING_REFETCH)).toEqual([1500, 3000, 4500]);
  });
});

describe("followPending", () => {
  /** A page whose view settles after `settledAfter` refetches; the first `failing` ones fail and leave the view as it was. */
  function page(settledAfter: number, failing = 0) {
    const ac = new AbortController();
    const seen = { loads: 0, sleeps: [] as number[] };
    let pending = true;
    const deps = {
      pending: () => pending,
      load: async () => {
        seen.loads++;
        if (seen.loads > failing && seen.loads >= settledAfter) pending = false;
      },
      sleep: async (ms: number) => {
        seen.sleeps.push(ms);
      },
      signal: ac.signal,
    };
    return { ac, seen, deps };
  }

  test("refetches until the view is settled", async () => {
    const p = page(5);
    await followPending(p.deps);
    expect(p.seen).toEqual({ loads: 5, sleeps: [1500, 1500, 1500, 5000, 5000] });
  });
  test("a view that is not pending is left alone", async () => {
    const p = page(1);
    await followPending({ ...p.deps, pending: () => false });
    expect(p.seen).toEqual({ loads: 0, sleeps: [] });
  });
  test("a failed refetch does not end it", async () => {
    const p = page(1, 2);
    await followPending(p.deps);
    expect(p.seen.loads).toBe(3);
  });
  test("a queue that never settles is given up", async () => {
    const p = page(Infinity);
    await followPending(p.deps);
    expect(p.seen.loads).toBe(180);
  });
  test("leaving during the pause means no further refetch", async () => {
    const p = page(Infinity);
    await followPending({ ...p.deps, sleep: async () => p.ac.abort() });
    expect(p.seen.loads).toBe(0);
  });
  test("leaving during a refetch means no further pause", async () => {
    const p = page(Infinity);
    await followPending({
      ...p.deps,
      load: async () => {
        p.seen.loads++;
        p.ac.abort();
      },
    });
    expect(p.seen).toEqual({ loads: 1, sleeps: [1500] });
  });
});

describe("Song edit", () => {
  const song = (title: string, angle: string | null, revision: number) => ({ title, angle, revision });

  test("nothing changed: nothing to send", () => {
    expect(songEditPatch(startSongEdit(song("A", null, 3)))).toBeNull();
    expect(songEditPatch({ ...startSongEdit(song("A", "beta", 3)), title: "  A ", angle: " beta " })).toBeNull();
    expect(songEditPatch({ ...startSongEdit(song("A", null, 3)), title: "  " })).toBeNull();
  });
  test("only the changed fields are sent; an emptied angle is cleared", () => {
    expect(songEditPatch({ ...startSongEdit(song("A", "beta", 3)), title: " C " })).toEqual({ revision: 3, title: "C" });
    expect(songEditPatch({ ...startSongEdit(song("A", "beta", 3)), angle: "" })).toEqual({ revision: 3, angle: null });
  });
  test("a rename made meanwhile is refused by revision, then kept", () => {
    // the page keeps loading newer views while the form is open: the form answers for the Song it was opened on
    let edit = { ...startSongEdit(song("A", null, 3)), angle: "gamma" };
    expect(songEditPatch(edit)).toEqual({ revision: 3, angle: "gamma" });
    // the server is at revision 4 with title "B": 409, reload, rebase, save again
    edit = rebaseSongEdit(edit, song("B", null, 4));
    expect(edit).toMatchObject({ title: "B", angle: "gamma" });
    expect(songEditPatch(edit)).toEqual({ revision: 4, angle: "gamma" });
  });
  test("an angle filled by a settle, which leaves the revision alone, is not cleared by a title edit", () => {
    let edit = { ...startSongEdit(song("A", null, 3)), title: "C" };
    expect(songEditPatch(edit)).toEqual({ revision: 3, title: "C" });
    edit = rebaseSongEdit(edit, song("A", "alpha", 3));
    expect(songEditPatch(edit)).toEqual({ revision: 3, title: "C" });
  });
  test("a rebase keeps what the user typed", () => {
    const edit = rebaseSongEdit({ ...startSongEdit(song("A", "beta", 3)), title: "C", angle: "" }, song("B", "delta", 4));
    expect(songEditPatch(edit)).toEqual({ revision: 4, title: "C", angle: null });
  });
});

describe("songActionsKey", () => {
  const view = {
    song: { revision: 2 },
    pending: false,
    pick: { last_event_id: "e1", pending: false },
    takes: [{ id: "t1", stars: null as number | null, status: "draft" }],
    proposals: [{ id: "p1" }],
  };
  test("the same view loaded again asks for nothing", () => {
    expect(songActionsKey(structuredClone(view))).toBe(songActionsKey(view));
  });
  test("whatever the actions derive from asks again", () => {
    const changed = [
      null,
      { ...view, song: { revision: 3 } },
      { ...view, pending: true },
      { ...view, pick: null },
      { ...view, pick: { ...view.pick, last_event_id: "e2" } },
      { ...view, takes: [{ id: "t1", stars: 4, status: "draft" }] },
      { ...view, takes: [{ id: "t1", stars: null, status: "discarded" }] },
      { ...view, proposals: [] },
    ];
    expect(new Set([view, ...changed].map(songActionsKey)).size).toBe(changed.length + 1);
  });
});

describe("pinAction", () => {
  test("pin for an eligible take, unpin for the pinned one, nothing for a discarded take", () => {
    expect(pinAction(take("a", "2026-01-01T00:00:00Z"))).toBe("pin");
    expect(pinAction(take("a", "2026-01-01T00:00:00Z", { pinned: true }))).toBe("unpin");
    expect(pinAction(take("a", "2026-01-01T00:00:00Z", { status: "discarded" }))).toBe("none");
  });
  test("a pinned take that is discarded can still be unpinned", () => {
    expect(pinAction(take("a", "2026-01-01T00:00:00Z", { status: "discarded", pinned: true }))).toBe("unpin");
  });
});

describe("proposal actions", () => {
  const p = { id: "pp1", song_id: "s1", take_id: "t9" };
  test("accept maps to pin_pick with the proposal id", () => {
    expect(acceptProposalRequest(p)).toEqual({ op: "pin_pick", songId: "s1", body: { take_id: "t9", proposal_id: "pp1" } });
  });
  test("dismiss maps to dismiss_pick_proposal", () => {
    expect(dismissProposalRequest(p)).toEqual({ op: "dismiss_pick_proposal", proposalId: "pp1" });
  });
});

describe("tempoText", () => {
  const t = (requested_bpm: number | null, measured_bpm: number | null, mismatch = false, octave = false) => ({ requested_bpm, measured_bpm, mismatch, octave });
  test.each([
    ["agree", t(76, 75), "requested 76 · measured 75 ✓"],
    ["mismatch", t(76, 120, true), "requested 76 · measured 120 ⚠"],
    ["octave", t(76, 152, true, true), "requested 76 · measured 152 ≈"],
    ["requested only", t(76, null), "requested 76 · estimate"],
    ["measured only", t(null, 75), "measured 75"],
    ["none", t(null, null), ""],
  ])("%s", (_n, input, want) => {
    expect(tempoText(input)).toBe(want);
  });
  test("null yields an empty string", () => {
    expect(tempoText(null)).toBe("");
  });
});

describe("eventText", () => {
  test("renders the reason in plain words", () => {
    expect(eventText({ reason: "pin", to_source: "pinned" })).toBe("pinned");
    expect(eventText({ reason: "unpin", to_source: "stars" })).toBe("unpinned, now by stars");
    expect(eventText({ reason: "pin_ineligible", to_source: "newest" })).toBe("pin not eligible, now newest");
    expect(eventText({ reason: "initial", to_source: "newest" })).toBe("first Pick (newest)");
    expect(eventText({ reason: "emptied", to_source: "none" })).toBe("no take left");
    expect(eventText({ reason: "ladder", to_source: "ladder" })).toBe("by duels");
  });
});
