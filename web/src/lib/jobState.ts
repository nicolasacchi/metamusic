// Pure job/batch state helpers for the Jobs, Job and Batch pages (C84.3).
import type { components } from "../api/schema";

export type JobState = components["schemas"]["JobSummary"]["state"];
export type BatchState = components["schemas"]["Batch"]["state"];
export type Tone = "idle" | "busy" | "ok" | "bad" | "warn";
/** Who is looking. The SPA is only ever used by a human or a device; the agent face never shows this UI. */
export interface Viewer {
  kind: "human" | "device" | "agent";
}

export const JOB_STATES: readonly JobState[] = [
  "awaiting_confirmation",
  "queued",
  "submitting",
  "starting",
  "generating",
  "transferring",
  "ingesting",
  "cancelling",
  "failing",
  "completed",
  "failed",
  "cancelled",
  "expired",
];

const TERMINAL: ReadonlySet<JobState> = new Set<JobState>(["completed", "failed", "cancelled", "expired"]);

export const LIVE_STATES: readonly JobState[] = JOB_STATES.filter((s) => !TERMINAL.has(s));

const LABELS: Record<JobState, string> = {
  awaiting_confirmation: "Awaiting approval",
  queued: "Queued",
  submitting: "Submitting",
  starting: "Starting",
  generating: "Generating",
  transferring: "Transferring",
  ingesting: "Ingesting",
  cancelling: "Terminating",
  failing: "Failing",
  completed: "Completed",
  failed: "Failed",
  cancelled: "Cancelled",
  expired: "Expired",
};

export function stateLabel(s: JobState): string {
  return LABELS[s];
}

export function stateTone(s: JobState): Tone {
  switch (s) {
    case "completed":
      return "ok";
    case "failed":
    case "failing":
      return "bad";
    case "cancelled":
    case "expired":
    case "cancelling":
      return "warn";
    case "queued":
    case "awaiting_confirmation":
      return "idle";
    default:
      return "busy";
  }
}

export function isTerminal(s: JobState): boolean {
  return TERMINAL.has(s);
}

/** Terminate is offered on every non-terminal job (cancelling included: cancel is idempotent) to a human or device. */
export function canCancel(job: { state: JobState }, viewer: Viewer): boolean {
  return viewer.kind !== "agent" && !TERMINAL.has(job.state);
}

export function canCancelBatch(batch: { state: BatchState }, viewer: Viewer): boolean {
  return viewer.kind !== "agent" && (batch.state === "active" || batch.state === "awaiting_confirmation");
}

export function isLive(jobs: readonly { state: JobState }[]): boolean {
  return jobs.some((j) => !TERMINAL.has(j.state));
}

export const POLL_MS = 5000;

/** Delay before the next list_jobs poll, or null when no job is live (polling stops). */
export function pollDelayMs(jobs: readonly { state: JobState }[]): number | null {
  return isLive(jobs) ? POLL_MS : null;
}

export interface FollowDeps<J extends { state: JobState }> {
  initial: J;
  /** wait_for_job(since_state); null on failure. */
  wait: (since: JobState) => Promise<J | null>;
  onJob: (j: J) => void;
  onError?: () => void;
  /** False once the page is unmounted. */
  active: () => boolean;
}

/** Long-polls until the job is terminal, the page is unmounted or a wait fails. */
export async function followJob<J extends { state: JobState }>(d: FollowDeps<J>): Promise<void> {
  let cur = d.initial;
  while (d.active() && !TERMINAL.has(cur.state)) {
    const next = await d.wait(cur.state);
    if (!d.active()) return;
    if (next === null) return void d.onError?.();
    cur = next;
    d.onJob(next);
  }
}

// Started takes, furthest along first. A cancelling or failing one can stay so for minutes: it never hides a running one.
const STARTED: readonly JobState[] = ["ingesting", "transferring", "generating", "starting", "submitting", "cancelling", "failing"];
/** provider.MaxWorkers: at most this many takes render at once. */
const MAX_WORKERS = 2;

/**
 * The takes whose next change refreshes the batch page, at most three: one started take per worker, those furthest along
 * first, and the next one waiting to start (it starts, or a terminated batch cancels it, while the started ones settle).
 */
export function watchedJobs<J extends { state: JobState }>(jobs: readonly J[]): J[] {
  const started = jobs.filter((j) => STARTED.includes(j.state)).sort((a, b) => STARTED.indexOf(a.state) - STARTED.indexOf(b.state));
  const waiting = jobs.find((j) => j.state === "queued" || j.state === "awaiting_confirmation");
  return [...started.slice(0, MAX_WORKERS), ...(waiting ? [waiting] : [])];
}

export interface FollowBatchDeps<J extends { id: string; state: JobState }> {
  /** get_batch into the page; false on failure. */
  load: () => Promise<boolean>;
  /** The batch as the page shows it. */
  batch: () => { state: BatchState; jobs: readonly J[] } | null;
  /** wait_for_job(job.state), at most POLL_MS: true when it answered, changed or not; false on failure (never rejects). */
  wait: (job: J, signal: AbortSignal) => Promise<boolean>;
  sleep: (ms: number) => Promise<void>;
  /** Resolves once the page is visible: at once when it already is. */
  visible: () => Promise<void>;
  /** Aborted once the page is unmounted. */
  signal: AbortSignal;
}

/**
 * Loads the batch and keeps it current until it is over or the page is unmounted: a refresh as soon as a watched take changes
 * state, and at least every POLL_MS. After a failure, and once every take has ended but the batch has not, it only polls.
 * A hidden page pauses and refreshes as soon as it is shown again.
 */
export async function followBatch<J extends { id: string; state: JobState }>(d: FollowBatchDeps<J>): Promise<void> {
  // A wait that lost the race is still good for the next round while its take is watched in the same state; else it is aborted.
  const open = new Map<string, { answer: Promise<boolean>; ac: AbortController }>();
  const keyOf = (j: J) => `${j.id} ${j.state}`;
  const closeExcept = (keep: ReadonlySet<string>) => {
    for (const [key, w] of open) {
      if (keep.has(key)) continue;
      open.delete(key);
      w.ac.abort();
    }
  };
  const firstAnswer = (watched: readonly J[]): Promise<boolean> => {
    closeExcept(new Set(watched.map(keyOf)));
    return Promise.race(
      watched.map((j) => {
        const key = keyOf(j);
        const kept = open.get(key);
        if (kept) return kept.answer;
        const ac = new AbortController();
        const answer = d.wait(j, ac.signal).finally(() => {
          if (open.get(key)?.ac === ac) open.delete(key);
        });
        open.set(key, { answer, ac });
        return answer;
      }),
    );
  };
  d.signal.addEventListener("abort", () => closeExcept(new Set()), { once: true });
  for (let ok = await d.load(); !d.signal.aborted; ok = await d.load()) {
    const b = d.batch();
    if (b === null) return;
    const watched = watchedJobs(b.jobs);
    if (watched.length === 0 && b.state !== "active") return;
    if (!ok || watched.length === 0 || !(await firstAnswer(watched))) {
      if (d.signal.aborted) return;
      await d.sleep(POLL_MS);
    }
    await d.visible();
    if (d.signal.aborted) return;
  }
}

export type Loaded<T> = { data: T } | { error: string };

/**
 * A load shared by several callers (the follow loop, a terminate): an answer overtaken by a newer load is dropped, because it
 * may be older than what is shown. Resolves false when the shown answer is a failure.
 */
export function newestLoad<T>(read: () => Promise<Loaded<T>>, show: (r: Loaded<T>) => void): () => Promise<boolean> {
  let newest = 0;
  return async () => {
    const mine = ++newest;
    const r = await read();
    if (mine !== newest) return true;
    show(r);
    return "data" in r;
  };
}

/** The Ledger tab fetches its first page once: an empty ledger must not trigger a refetch loop. */
export function shouldLoadLedger(tab: string, loaded: boolean): boolean {
  return tab === "ledger" && !loaded;
}
