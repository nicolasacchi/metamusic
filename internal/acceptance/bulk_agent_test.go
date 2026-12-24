package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nicolasacchi/metamusic/internal/app"
	"github.com/nicolasacchi/metamusic/internal/archivetest"
	"github.com/nicolasacchi/metamusic/internal/config"
	"github.com/nicolasacchi/metamusic/internal/engine/yue2"
	"github.com/nicolasacchi/metamusic/internal/library/librarytest"
	"github.com/nicolasacchi/metamusic/internal/money"
	"github.com/nicolasacchi/metamusic/internal/provider"
	"github.com/nicolasacchi/metamusic/internal/provider/runpod/pods"
	"github.com/nicolasacchi/metamusic/internal/servertest"
	"github.com/nicolasacchi/metamusic/internal/synth"
	"github.com/nicolasacchi/metamusic/internal/testtools"
)

// The cross-language half of the pod tests: the Python agent of the worker image, as a process, against this server over loopback HTTP.
// fake.PodSim is written in Go from the same plan as the server, so it cannot show where the agent and the server read the plan
// differently; this can. The agent runs on the bare interpreter (it needs only the standard library), so on top of the ffmpeg every
// ingesting rig needs, the job that runs this package needs python3: testtools.Require skips without either, and fails under
// MM_REQUIRE_MEDIA_TOOLS=1 (the CI go shards).

const agentClockScale = 20 // both sides run on a clock this many times faster than the wall

// pollTap is one exchange of the poll route as it went over the wire.
type pollTap struct {
	req    pods.PollRequest
	raw    string
	status int // 0 while the server holds the poll
}

// agentWorld is the RunPod of these tests (pods.API): a create starts the agent with exactly the environment of the create body, plus what
// RunPod injects and what the image sets. Its HTTP side is what the agent's Terminator calls.
type agentWorld struct {
	t       *testing.T
	worker  string // the worker source tree
	vae     string // MM_YUE2_VAE_DIR of the image: a hub cache with the baked revision in refs/main
	audio   string
	tmp     string // the agent's temp dir: a killed one leaves its take's directory behind
	clock   string // MM_TEST_CLOCK
	runpod  *httptest.Server
	mu      sync.Mutex
	seq     int
	pods    map[string]*agentPod
	taps    []*pollTap
	refusal func(pods.PollRequest) bool // answer 503 before the handler sees the poll
	lose    bool                        // drop the connection instead of sending the next answer that hands a take
}

type agentPod struct {
	pod   pods.Pod
	cmd   *exec.Cmd
	log   *syncBuffer
	dead  chan struct{}
	ended string // who ended it: "agent" (its Terminator) or "app"
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

const agentPodKey = "synthetic-pod-scoped-key" // what RunPod injects as RUNPOD_API_KEY

func newAgentWorld(t *testing.T) *agentWorld {
	t.Helper()
	worker, err := filepath.Abs("../../worker/src")
	if err != nil {
		t.Fatal(err)
	}
	w := &agentWorld{t: t, worker: worker, vae: t.TempDir(), audio: t.TempDir(), tmp: t.TempDir(), pods: map[string]*agentPod{}}
	refs := filepath.Join(w.vae, "models--"+strings.ReplaceAll(yue2.WeightsRepoVAE, "/", "--"), "refs")
	if err := os.MkdirAll(refs, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refs, "main"), []byte(yue2.Weights[yue2.WeightsRepoVAE]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.runpod = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/v2/pods/")
		if !ok || r.Method != http.MethodDelete || r.Header.Get("Authorization") != "Bearer "+agentPodKey {
			t.Errorf("the agent's Terminator sent %s %s", r.Method, r.URL.Path)
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
		go w.end(id, "agent") // the platform kills the container after it answered
	}))
	t.Cleanup(w.runpod.Close)
	return w
}

// killAll ends every container that still runs.
func (w *agentWorld) killAll() {
	w.mu.Lock()
	ids := slices.Collect(maps.Keys(w.pods))
	w.mu.Unlock()
	for _, id := range ids {
		w.end(id, "test")
	}
}

// renders puts n takes' worth of distinct audio where the agent's fake model finds it.
func (w *agentWorld) renders(n int) {
	w.t.Helper()
	for i := range n {
		dst := filepath.Join(w.audio, fmt.Sprintf("%03d.flac", i))
		if err := synth.FLACUncalibrated(w.t.Context(), testtools.Tools(), dst, synth.Tone{Seconds: 3, BPM: 120, Variant: i + 1}, synth.StyleYuE2); err != nil {
			w.t.Fatal(err)
		}
	}
}

// end kills a pod's container; the first caller is the one that ended it.
func (w *agentWorld) end(id, by string) {
	w.mu.Lock()
	p := w.pods[id]
	if p != nil && p.ended == "" {
		p.ended = by
	}
	w.mu.Unlock()
	if p == nil {
		return
	}
	_ = p.cmd.Process.Kill()
	<-p.dead
}

func (w *agentWorld) CreatePod(_ context.Context, b pods.CreateBody) (pods.Pod, error) {
	if err := b.Validate(); err != nil {
		return pods.Pod{}, pods.ErrInvalid
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seq++
	id := fmt.Sprintf("agentpod%02d", w.seq)
	env := maps.Clone(b.Env)
	maps.Copy(env, map[string]string{
		"RUNPOD_POD_ID": id, "RUNPOD_API_KEY": agentPodKey, // injected by RunPod
		"MM_YUE2_VAE_DIR": w.vae, "MM_WORKER_BUILD": strings.Repeat("c", 40), "HF_HUB_OFFLINE": "1", // set by worker/Dockerfile
		"PYTHONPATH": w.worker, "PYTHONDONTWRITEBYTECODE": "1", "PATH": os.Getenv("PATH"), "TMPDIR": w.tmp,
		"MM_TEST_CLOCK": w.clock, "MM_TEST_AUDIO": w.audio, "MM_TEST_RUNPOD_API": w.runpod.URL + "/v2",
	})
	p := &agentPod{cmd: exec.Command("python3", "testdata/pod_agent.py"), log: &syncBuffer{}, dead: make(chan struct{}),
		pod: pods.Pod{ID: id, Name: b.Name, Status: pods.StatusRunning, Image: b.Image, Priced: true, CostPPH: 340_000}}
	for k, v := range env {
		p.cmd.Env = append(p.cmd.Env, k+"="+v)
	}
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	if err := p.cmd.Start(); err != nil {
		return pods.Pod{}, err
	}
	go func() { _ = p.cmd.Wait(); close(p.dead) }()
	w.pods[id] = p
	return p.pod, nil
}

func (p *agentPod) alive() bool {
	select {
	case <-p.dead:
		return false
	default:
		return true
	}
}

func (w *agentWorld) GetPod(_ context.Context, id string) (pods.Pod, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.pods[id]; p != nil && p.alive() {
		return p.pod, nil
	}
	return pods.Pod{}, pods.ErrPodGone
}

func (w *agentWorld) ListPods(context.Context) ([]pods.Pod, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []pods.Pod
	for _, p := range w.pods {
		if p.alive() {
			out = append(out, p.pod)
		}
	}
	return out, nil
}

func (w *agentWorld) DeletePod(_ context.Context, id string) error { w.end(id, "app"); return nil }
func (w *agentWorld) CancelQueued(context.Context, string) error   { return nil }

func (w *agentWorld) PodLogsTail(context.Context, string, int) ([]string, error) { return nil, nil }

func (w *agentWorld) CatalogSecurePrices(_ context.Context, ids []string) (map[string]money.MicroUSD, error) {
	out := map[string]money.MicroUSD{}
	for _, id := range ids {
		out[id] = 340_000
	}
	return out, nil
}

func (w *agentWorld) PodBilling(context.Context, time.Time, time.Time, []string) ([]provider.BillBucket, error) {
	return nil, nil
}

// tap records every exchange of the poll route and injects its outages.
func (w *agentWorld) tap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		x := &pollTap{raw: string(raw)}
		_ = json.Unmarshal(raw, &x.req)
		w.mu.Lock()
		refuse := w.refusal != nil && w.refusal(x.req)
		if !refuse {
			w.taps = append(w.taps, x)
		}
		w.mu.Unlock()
		if refuse {
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		w.mu.Lock()
		x.status = rec.Code
		lost := w.lose && strings.Contains(rec.Body.String(), `"action":"take"`)
		if lost {
			w.lose = false
		}
		w.mu.Unlock()
		if lost {
			panic(http.ErrAbortHandler)
		}
		maps.Copy(rw.Header(), rec.Header())
		rw.WriteHeader(rec.Code)
		_, _ = rw.Write(rec.Body.Bytes())
	})
}

func (w *agentWorld) refuse(f func(pods.PollRequest) bool) {
	w.mu.Lock()
	w.refusal = f
	w.mu.Unlock()
}

func (w *agentWorld) exchanges() []pollTap {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]pollTap, len(w.taps))
	for i, x := range w.taps {
		out[i] = *x
	}
	return out
}

// done is the report the server got for an attempt (one it refused is not recorded).
func (w *agentWorld) done(attempt string) *pods.PollDone {
	for _, x := range w.exchanges() {
		if x.req.Done != nil && x.req.Done.AttemptID == attempt {
			return x.req.Done
		}
	}
	return nil
}

func (w *agentWorld) logs() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var b strings.Builder
	for id, p := range w.pods {
		fmt.Fprintf(&b, "--- %s (ended by %q)\n%s", id, p.ended, p.log)
	}
	return b.String()
}

// agentRig is the pod rig with the real agent behind it and the production loops (runner, reconciler, lifecycle) running on the fast clock.
func agentRig(t *testing.T) (*servertest.Rig, *agentWorld) {
	t.Helper()
	testtools.Require(t, "ffmpeg", "python3")
	w := newAgentWorld(t)
	w.renders(8)
	tpl := archivetest.SyntheticArchive(t, "acceptance")
	o := servertest.Options{Archive: &tpl, Backend: "fake", Pods: &servertest.PodsOptions{API: w, Config: func(c *config.Config) { c.PodMinTakes = 1 }}}
	o.M2b.Media = true
	o.M2b.Override = func(s *app.Services) { s.Server.Pods = w.tap(s.Server.Pods) }
	r := servertest.New(t, o)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := r.Runner.Step(ctx); err != nil {
		t.Fatalf("runner step: %v", err)
	}
	if err := r.Reconciler.Pass(ctx); err != nil {
		t.Fatalf("reconciler pass: %v", err)
	}
	base, wall := r.Clock.Now(), time.Now()
	w.clock = fmt.Sprintf("%d,%.6f,%d", librarytest.FixedNow.Unix(), float64(wall.Add(-base.Sub(librarytest.FixedNow)/agentClockScale).UnixMicro())/1e6, agentClockScale)
	var wg sync.WaitGroup
	wg.Go(func() {
		for ctx.Err() == nil {
			r.Clock.Set(base.Add(time.Since(wall) * agentClockScale))
			time.Sleep(2 * time.Millisecond)
		}
	})
	wg.Go(func() { _ = r.Runner.Run(ctx) })
	wg.Go(func() { _ = r.Reconciler.Run(ctx) })
	wg.Go(func() { _ = r.Services.PodLifecycle.Run(ctx) })
	t.Cleanup(func() { cancel(); wg.Wait(); w.killAll() }) // the server's Close waits for a poll it holds: no agent may be left
	return r, w
}

// until waits for done, and on a timeout shows both sides.
func (w *agentWorld) until(t *testing.T, r *servertest.Rig, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("%s never happened\npods: %s\nassignments: %s\nevents:\n%s\nagent:\n%s", what, rowsDump(t, r, `SELECT id, state, error_code, last_reported FROM pods`),
		rowsDump(t, r, `SELECT attempt_id, status, error_code, execution_ms FROM pod_assignments`), agentEvents(t, r), w.logs())
}

// agentEvents is the event log of every job, in order.
func agentEvents(t *testing.T, r *servertest.Rig) string {
	t.Helper()
	return rowsDump(t, r, `SELECT substr(job_id, -4), event, COALESCE(from_state, ''), COALESCE(to_state, ''), COALESCE(code, ''), COALESCE(detail_json, '') FROM job_events ORDER BY id`)
}

func attemptOf(t *testing.T, r *servertest.Rig, job string) string {
	t.Helper()
	if n := scalar(t, r, `SELECT COUNT(*) FROM job_attempts WHERE job_id = ?`, job); n != "1" {
		t.Errorf("job %s has %s attempts, want 1\n%s", job, n, agentEvents(t, r))
	}
	return scalar(t, r, `SELECT id FROM job_attempts WHERE job_id = ? ORDER BY n LIMIT 1`, job)
}

// checkHealthy holds after every scenario: the agent announced the ref the server submitted, nothing was read as a provider requeue, and the
// server refused no poll and no start.
func (w *agentWorld) checkHealthy(t *testing.T, r *servertest.Rig) {
	t.Helper()
	if n := scalar(t, r, `SELECT COUNT(*) FROM job_attempts WHERE announced_ref IS NOT NULL AND announced_ref IS NOT ref`); n != "0" {
		t.Errorf("%s attempts were announced under another id than their ref: %s", n, rowsDump(t, r, `SELECT id, ref, announced_ref FROM job_attempts`))
	}
	if n := scalar(t, r, `SELECT COUNT(*) FROM job_events WHERE event IN ('start_conflict','provider_requeue')`); n != "0" {
		t.Errorf("%s start conflicts or requeues", n)
	}
	if n := scalar(t, r, `SELECT COUNT(*) FROM ledger WHERE reason = 'topup_requeue'`); n != "0" {
		t.Errorf("%s topup_requeue reserves", n)
	}
	if n := scalar(t, r, `SELECT COUNT(*) FROM provider_trips`); n != "0" {
		t.Errorf("%s trips: %s", n, rowsDump(t, r, `SELECT backend, reason FROM provider_trips`))
	}
	for _, x := range w.exchanges() {
		if x.status != 0 && x.status != http.StatusOK {
			t.Errorf("poll %s answered %d", x.raw, x.status)
		}
	}
	if t.Failed() {
		t.Logf("events:\n%s\nagent:\n%s", agentEvents(t, r), w.logs())
	}
}

// ended waits until the batch is finished and its one pod is gone and settled, and wants the pod to have ended itself on the stop answer.
func (w *agentWorld) ended(t *testing.T, r *servertest.Rig, batch string) {
	t.Helper()
	w.until(t, r, "the end of the batch", func() bool {
		return scalar(t, r, `SELECT state FROM batches WHERE id = ?`, batch) == "finished" &&
			scalar(t, r, `SELECT COUNT(*) FROM pods WHERE batch_id = ? AND (state <> 'terminated' OR settled = 0)`, batch) == "0"
	})
	if n := scalar(t, r, `SELECT COUNT(*) FROM pods WHERE batch_id = ?`, batch); n != "1" {
		t.Errorf("%s pods for one batch", n)
	}
	ref := scalar(t, r, `SELECT provider_ref FROM pods WHERE batch_id = ?`, batch)
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.pods[ref]; p == nil {
		t.Errorf("no pod %s", ref)
	} else if p.ended != "agent" {
		t.Errorf("pod %s was ended by %q, want its own Terminator after the stop answer\n%s", ref, p.ended, p.log)
	}
}

// agentBatch creates a batch with one take per style, in order: the markers steer the render (testdata/pod_agent.py).
func agentBatch(t *testing.T, r *servertest.Rig, key string, styles ...string) (batch string, jobs []string) {
	t.Helper()
	h := r.Human(t)
	mother := yue2Mother(t, r)
	var items []any
	for _, s := range styles {
		items = append(items, map[string]any{"mode": "style_edit", "parent_track_id": mother, "n_seeds": 1, "patch": map[string]any{"style": "warm pop " + s}})
	}
	est := obj(h.OK(t, "POST", "/api/generations/estimate", map[string]any{"items": items, "options": map[string]any{"backend": provider.BackendFakePod, "tier_b": false}}))
	resp := h.Do(t, "POST", "/human/api/generations", map[string]any{"confirmation_token": est["confirmation_token"], "rationale": "real agent"}, "Idempotency-Key", key)
	if resp.Status != 201 {
		t.Fatalf("create: %d %s", resp.Status, resp.Body)
	}
	b := obj(resp.JSON(t))
	for _, j := range arr(b["jobs"]) {
		jobs = append(jobs, obj(j)["id"].(string))
	}
	return b["id"].(string), jobs
}

// TestAcceptance_Bulk_RealAgent drives the pod protocol with the real agent. One pod runs the first batch: a take that outlasts a
// heartbeat, one cancelled in mid-render, one whose worker fails, one during an outage of the poll route, one after it, one whose answer
// is lost on the wire, and one more; the end of the batch is the stop answer, which the agent obeys by deleting its pod. A second batch is
// cancelled as a whole: the stop comes in mid-take. The scenarios follow each other on one pod, so the first failure ends the test.
func TestAcceptance_Bulk_RealAgent(t *testing.T) {
	t.Parallel()
	r, w := agentRig(t)
	state := func(job string) string { s, _ := jobState(t, r, job); return s }
	announced := func(job string) func() bool {
		return func() bool {
			return state(job) == "generating" && scalar(t, r, `SELECT COUNT(*) FROM job_attempts WHERE job_id = ? AND announced_at IS NOT NULL`, job) == "1"
		}
	}
	ended := func(t *testing.T, job, want string) {
		t.Helper()
		w.until(t, r, "the end of job "+job, func() bool { return terminalJob(state(job)) })
		if s, c := jobState(t, r, job); s != want {
			t.Errorf("job %s: %s %s, want %s", job, s, c, want)
		}
	}
	// reported waits for the end of the job in the state want, and for the agent's one report of it.
	reported := func(t *testing.T, job, want, code string) *pods.PollDone {
		t.Helper()
		ended(t, job, want)
		att := attemptOf(t, r, job)
		// a job may end on its uploaded result before the agent's report gets through
		w.until(t, r, "the agent's report of job "+job, func() bool { return w.done(att) != nil })
		d := w.done(att)
		if (code == "" && (d.Status != "ok" || d.ErrorCode != nil)) || (code != "" && (d.Status != "error" || d.ErrorCode == nil || *d.ErrorCode != code)) {
			t.Errorf("job %s: done %+v, want error code %q", job, d, code)
		}
		return d
	}
	failureText := func(job string) string {
		return scalar(t, r, `SELECT json_extract(detail_json, '$.text') FROM job_events WHERE job_id = ? AND to_state = 'failed'`, job)
	}

	batch, jobs := agentBatch(t, r, "agent-run", "fake:slow=40", "fake:slow=150", "fake:fail=worker_error", "fake:slow=65", "fake:slow=20", "", "")
	for _, sc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"a take from idle to done", func(t *testing.T) {
			if d := reported(t, jobs[0], "completed", ""); d.ExecutionMS < 40_000 {
				t.Errorf("done %+v after a 40 s render", d)
			}
			att, busy := attemptOf(t, r, jobs[0]), 0
			for _, x := range w.exchanges() {
				if x.req.State == "busy" && x.req.AttemptID != nil && *x.req.AttemptID == att {
					busy++
				}
			}
			if busy == 0 {
				t.Errorf("no busy poll named attempt %s", att)
			}
			w.checkHealthy(t, r)
		}},
		{"a cancel while running", func(t *testing.T) {
			w.until(t, r, "the start of the take", announced(jobs[1]))
			r.Human(t).OK(t, "POST", "/api/jobs/"+jobs[1]+"/cancel", map[string]any{})
			if d := reported(t, jobs[1], "cancelled", "ATTEMPT_CLOSED"); d.ExecutionMS >= 150_000 {
				t.Errorf("the render went on to its end after the cancel: %+v", d)
			}
		}},
		{"the worker fails", func(t *testing.T) {
			reported(t, jobs[2], "failed", "PIPELINE_ERROR")
			if text := failureText(jobs[2]); !strings.HasPrefix(text, "PIPELINE_ERROR: ") {
				t.Errorf("the failure's text is %q: the worker's code is lost", text)
			}
		}},
		{"the poll route fails and recovers", func(t *testing.T) {
			w.until(t, r, "the start of the take", announced(jobs[3]))
			var refused, reports atomic.Int32
			w.refuse(func(q pods.PollRequest) bool { // the busy polls, then the report three times
				if q.Done != nil {
					reports.Add(1)
				}
				if reports.Load() > 3 {
					return false
				}
				refused.Add(1)
				return true
			})
			reported(t, jobs[3], "completed", "")
			w.refuse(nil)
			if n := refused.Load(); n < 4 {
				t.Errorf("%d polls were refused, want a busy one and three reports", n)
			}
		}},
		{"a take answer is lost", func(t *testing.T) {
			w.until(t, r, "the start of the take before it", announced(jobs[4]))
			w.mu.Lock()
			w.lose = true
			w.mu.Unlock()
			reported(t, jobs[4], "completed", "")
			ended(t, jobs[5], "failed")
			if text := failureText(jobs[5]); text != "ANSWER_LOST" {
				t.Errorf("the failure's text is %q, want ANSWER_LOST", text)
			}
			if d := w.done(attemptOf(t, r, jobs[5])); d != nil {
				t.Errorf("the agent reported a take it never got: %+v", d)
			}
			reported(t, jobs[6], "completed", "")
		}},
		{"the stop answer", func(t *testing.T) {
			w.ended(t, r, batch)
			w.checkHealthy(t, r)
			if n := scalar(t, r, `SELECT COUNT(*) FROM ledger WHERE batch_id = ? AND kind = 'settle' AND reason = 'execution_unknown'`, batch); n != "1" {
				t.Errorf("%s takes settled at their time bound, want the one whose answer was lost", n)
			}
			if n := ledgerSum(t, r, batch, "settle", "excess"); n != 0 {
				t.Errorf("an excess of %d", n)
			}
		}},
		{"a stop in mid-take", func(t *testing.T) {
			batch, jobs := agentBatch(t, r, "agent-stop", "fake:slow=150")
			w.until(t, r, "the start of the take", announced(jobs[0]))
			r.Human(t).OK(t, "POST", "/api/batches/"+batch+"/cancel", map[string]any{"reason": "stop"})
			w.ended(t, r, batch)
			if s := state(jobs[0]); s != "cancelled" {
				t.Errorf("the take is %s", s)
			}
			w.checkHealthy(t, r)
		}},
	} {
		if !t.Run(sc.name, sc.run) {
			return
		}
	}
}
