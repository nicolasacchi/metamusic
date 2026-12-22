import { describe, expect, test } from "bun:test";
import { JOB_STATES, POLL_MS, canCancel, canCancelBatch, followBatch, followJob, isLive, isTerminal, newestLoad, pollDelayMs, shouldLoadLedger, stateLabel, stateTone, watchedJobs, type BatchState, type JobState, type Loaded } from "./jobState";

const TERMINAL: JobState[] = ["completed", "failed", "cancelled", "expired"];

describe("jobState", () => {
  test("every state has a label and a tone", () => {
    for (const s of JOB_STATES) {
      expect(stateLabel(s).length).toBeGreaterThan(0);
      expect(["idle", "busy", "ok", "bad", "warn"]).toContain(stateTone(s));
    }
  });

  test("terminal states are exactly completed, failed, cancelled, expired", () => {
    expect(JOB_STATES.filter(isTerminal).sort()).toEqual([...TERMINAL].sort());
  });

  test("canCancel: terminal => false; non-terminal => true for human and device", () => {
    for (const s of JOB_STATES) {
      for (const kind of ["human", "device"] as const) expect(canCancel({ state: s }, { kind })).toBe(!TERMINAL.includes(s));
    }
  });

  test("canCancel: the agent-only UI is never shown", () => {
    for (const s of JOB_STATES) expect(canCancel({ state: s }, { kind: "agent" })).toBe(false);
  });

  test("canCancelBatch follows the batch state", () => {
    expect(canCancelBatch({ state: "active" }, { kind: "human" })).toBe(true);
    expect(canCancelBatch({ state: "awaiting_confirmation" }, { kind: "human" })).toBe(true);
    for (const s of ["finished", "rejected", "expired"] as const) expect(canCancelBatch({ state: s }, { kind: "human" })).toBe(false);
    expect(canCancelBatch({ state: "active" }, { kind: "agent" })).toBe(false);
  });

  test("polling stops when no job is live", () => {
    expect(isLive([{ state: "completed" }, { state: "failed" }])).toBe(false);
    expect(isLive([])).toBe(false);
    expect(isLive([{ state: "completed" }, { state: "generating" }])).toBe(true);
    expect(pollDelayMs([{ state: "cancelled" }])).toBeNull();
    expect(pollDelayMs([{ state: "queued" }])).toBe(5000);
  });
});

describe("followJob", () => {
  const job = (state: JobState) => ({ state });

  test("loops until terminal and reports every job", async () => {
    const seq = ["queued", "generating", "completed"] as const;
    let i = 0;
    const seen: string[] = [];
    const calls: (string | undefined)[] = [];
    await followJob({
      initial: job("queued"),
      wait: async (since) => {
        calls.push(since);
        return job(seq[++i]!);
      },
      onJob: (j) => seen.push(j.state),
      active: () => true,
    });
    expect(seen).toEqual(["generating", "completed"]);
    expect(calls).toEqual(["queued", "generating"]);
  });

  test("does not wait at all for a terminal job", async () => {
    let n = 0;
    await followJob({ initial: job("failed"), wait: async () => (n++, job("failed")), onJob: () => {}, active: () => true });
    expect(n).toBe(0);
  });

  test("stops when unmounted", async () => {
    let n = 0;
    let active = true;
    await followJob({
      initial: job("queued"),
      wait: async () => {
        n++;
        active = false;
        return job("generating");
      },
      onJob: () => {},
      active: () => active,
    });
    expect(n).toBe(1);
  });

  test("a failed wait stops the loop through onError", async () => {
    let err = 0;
    await followJob({ initial: job("queued"), wait: async () => null, onJob: () => {}, onError: () => err++, active: () => true });
    expect(err).toBe(1);
  });
});

/** Promise.withResolvers, which the project's TypeScript lib (ES2023) does not declare. */
function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

describe("followBatch", () => {
  interface J {
    id: string;
    state: JobState;
  }
  const jobs = (...states: JobState[]): J[] => states.map((state, i) => ({ id: `j${i}`, state }));

  /** A page over a scripted server: each load answers the next view (null = a failed load), the last one repeats. */
  function page(views: ({ state: BatchState; jobs: J[] } | null)[], wait: (j: J, signal: AbortSignal) => Promise<boolean>, on: { sleep?: (ac: AbortController) => void; visible?: () => Promise<void> } = {}) {
    const ac = new AbortController();
    const seen = { loads: 0, waits: [] as string[], sleeps: [] as number[], shown: null as { state: BatchState; jobs: J[] } | null };
    const waiting = deferred<void>(); // the first wait has started
    const done = followBatch<J>({
      load: async () => {
        const v = views[Math.min(seen.loads++, views.length - 1)] ?? null;
        if (v) seen.shown = v;
        return v !== null;
      },
      batch: () => seen.shown,
      wait: (j, signal) => {
        seen.waits.push(`${j.id}:${j.state}`);
        waiting.resolve();
        return wait(j, signal);
      },
      visible: on.visible ?? (async () => {}),
      sleep: async (ms) => {
        seen.sleeps.push(ms);
        on.sleep?.(ac);
        if (seen.sleeps.length > 20) ac.abort(); // a loop that never ends fails its assertions instead of hanging
      },
      signal: ac.signal,
    });
    return { ac, seen, done, waiting: waiting.promise };
  }

  test("the last take is shown as soon as its wait answers, without a poll interval", async () => {
    const last = deferred<boolean>();
    const p = page([{ state: "active", jobs: jobs("completed", "ingesting") }, { state: "finished", jobs: jobs("completed", "completed") }], () => last.promise);
    await p.waiting;
    expect(p.seen).toMatchObject({ loads: 1, waits: ["j1:ingesting"] });
    last.resolve(true);
    await p.done;
    expect(p.seen.shown?.jobs.map((j) => j.state)).toEqual(["completed", "completed"]);
    expect(p.seen).toMatchObject({ loads: 2, sleeps: [] });
  });

  test("a queued take that moves refreshes the page while the running one stays put, whose wait is kept and not repeated", async () => {
    const views = [
      { state: "active" as const, jobs: jobs("submitting", "queued", "queued") },
      { state: "active" as const, jobs: jobs("submitting", "cancelled", "queued") },
      { state: "finished" as const, jobs: jobs("cancelled", "cancelled", "cancelled") },
    ];
    const p = page(views, (j) => (j.state === "queued" ? Promise.resolve(true) : deferred<boolean>().promise));
    await p.done;
    expect(p.seen).toMatchObject({ loads: 3, waits: ["j0:submitting", "j1:queued", "j2:queued"], sleeps: [] });
  });

  test("a failed wait or a failed refresh falls back to the poll interval and keeps following", async () => {
    let n = 0;
    const live = { state: "active" as const, jobs: jobs("generating") };
    const p = page([live, live, null, { state: "finished", jobs: jobs("completed") }], async () => ++n > 1);
    await p.done;
    // wait fails -> sleep -> load; wait answers -> load fails -> sleep (no second wait on the stale state) -> load
    expect(p.seen).toMatchObject({ loads: 4, waits: ["j0:generating", "j0:generating"], sleeps: [POLL_MS, POLL_MS] });
  });

  test("a batch whose takes have ended is polled until the batch itself is finished", async () => {
    const p = page([{ state: "active", jobs: jobs("completed") }, { state: "finished", jobs: jobs("completed") }], async () => true);
    await p.done;
    expect(p.seen).toMatchObject({ loads: 2, waits: [], sleeps: [POLL_MS] });
  });

  test("nothing is followed when the batch cannot be read or is over", async () => {
    const unread = page([null], async () => true);
    await unread.done;
    expect(unread.seen).toMatchObject({ loads: 1, waits: [], sleeps: [] });
    const over = page([{ state: "rejected", jobs: jobs("cancelled") }], async () => true);
    await over.done;
    expect(over.seen).toMatchObject({ loads: 1, waits: [], sleeps: [] });
  });

  test("leaving the page aborts the wait and loads nothing more", async () => {
    const p = page([{ state: "active", jobs: jobs("generating") }], (_j, signal) => {
      const { promise, resolve } = deferred<boolean>();
      signal.addEventListener("abort", () => resolve(false));
      return promise;
    });
    await p.waiting;
    p.ac.abort();
    await p.done;
    expect(p.seen).toMatchObject({ loads: 1, sleeps: [] });
  });

  test("leaving the page during the poll interval loads nothing more", async () => {
    const p = page([{ state: "active", jobs: jobs("generating") }], async () => false, { sleep: (ac) => ac.abort() });
    await p.done;
    expect(p.seen).toMatchObject({ loads: 1, sleeps: [POLL_MS] });
  });

  test("a wait that ends unchanged refreshes the page and is asked again, without a further delay", async () => {
    const live = { state: "active" as const, jobs: jobs("generating") };
    const p = page([live, live, { state: "finished", jobs: jobs("completed") }], async () => true);
    await p.done;
    expect(p.seen).toMatchObject({ loads: 3, waits: ["j0:generating", "j0:generating"], sleeps: [] });
  });

  test("of two running takes the later one ending first refreshes the page, also while a third is cancelling", async () => {
    const p = page([{ state: "active", jobs: jobs("generating", "cancelling", "generating") }, { state: "finished", jobs: jobs("completed", "cancelled", "completed") }], (j) =>
      j.id === "j2" ? Promise.resolve(true) : deferred<boolean>().promise,
    );
    await p.done;
    expect(p.seen).toMatchObject({ loads: 2, waits: ["j0:generating", "j2:generating"], sleeps: [] });
  });

  test("a take that is overtaken loses its wait, so no more than three are open", async () => {
    const signals = new Map<string, AbortSignal>();
    const views = [
      { state: "active" as const, jobs: jobs("generating", "generating", "starting", "queued", "queued") },
      { state: "active" as const, jobs: jobs("generating", "generating", "ingesting", "starting", "queued") },
      { state: "finished" as const, jobs: jobs("completed", "completed", "completed", "completed", "completed") },
    ];
    const open = new Set<string>();
    let most = 0;
    const p = page(views, (j, signal) => {
      signals.set(j.id, signal);
      most = Math.max(most, open.add(j.id).size);
      signal.addEventListener("abort", () => open.delete(j.id));
      if (j.id !== "j3" && j.id !== "j2") return deferred<boolean>().promise;
      open.delete(j.id);
      return Promise.resolve(true);
    });
    await p.done;
    expect(p.seen).toMatchObject({ loads: 3, waits: ["j0:generating", "j1:generating", "j3:queued", "j2:ingesting", "j4:queued"], sleeps: [] });
    expect(signals.get("j1")?.aborted).toBe(true);
    expect(signals.get("j0")?.aborted).toBe(false);
    expect(most).toBe(3);
  });

  test("a hidden page asks nothing until it is shown, then refreshes at once", async () => {
    const paused = deferred<void>();
    const shown = deferred<void>();
    const p = page([{ state: "active", jobs: jobs("generating") }, { state: "finished", jobs: jobs("completed") }], async () => true, {
      visible: () => {
        paused.resolve();
        return shown.promise;
      },
    });
    await paused.promise;
    expect(p.seen).toMatchObject({ loads: 1, waits: ["j0:generating"] });
    shown.resolve();
    await p.done;
    expect(p.seen).toMatchObject({ loads: 2, waits: ["j0:generating"], sleeps: [] });
  });

  test("watchedJobs: the two running takes furthest along and the next one waiting to start", () => {
    const ids = (...states: JobState[]) => watchedJobs(jobs(...states)).map((j) => j.id);
    expect(ids("completed", "starting", "ingesting", "queued", "queued")).toEqual(["j2", "j1", "j3"]);
    expect(ids("starting", "generating", "ingesting", "queued")).toEqual(["j2", "j1", "j3"]);
    expect(ids("queued", "queued")).toEqual(["j0"]);
    expect(ids("awaiting_confirmation", "awaiting_confirmation")).toEqual(["j0"]);
    expect(ids("completed", "cancelling")).toEqual(["j1"]);
    expect(ids("failing", "cancelling", "submitting")).toEqual(["j2", "j1"]);
    expect(ids("completed", "failed")).toEqual([]);
  });
  test("watchedJobs: every live state is watched when it is the only one", () => {
    for (const s of JOB_STATES) expect(watchedJobs(jobs(s))).toHaveLength(isTerminal(s) ? 0 : 1);
  });
});

describe("newestLoad", () => {
  test("an answer overtaken by a newer read is dropped, whichever way it ended", async () => {
    for (const late of [{ data: "old" }, { error: "old failure" }]) {
      const reads = [deferred<Loaded<string>>(), deferred<Loaded<string>>()];
      const shown: Loaded<string>[] = [];
      let n = 0;
      const load = newestLoad(() => reads[n++]!.promise, (r) => shown.push(r));
      const first = load();
      const second = load();
      reads[1]!.resolve({ data: "new" });
      expect(await second).toBe(true);
      reads[0]!.resolve(late);
      expect(await first).toBe(true); // not a failure of the page: the newer answer is on it
      expect(shown).toEqual([{ data: "new" }]);
    }
  });

  test("a failed read is shown and reported", async () => {
    const shown: Loaded<string>[] = [];
    expect(await newestLoad<string>(async () => ({ error: "no" }), (r) => shown.push(r))()).toBe(false);
    expect(shown).toEqual([{ error: "no" }]);
  });
});

describe("shouldLoadLedger", () => {
  test("loads once per visit, never again after a (possibly empty) load", () => {
    expect(shouldLoadLedger("ledger", false)).toBe(true);
    expect(shouldLoadLedger("ledger", true)).toBe(false);
    expect(shouldLoadLedger("jobs", false)).toBe(false);
  });
});
