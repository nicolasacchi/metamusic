// Package servertest builds complete in-process servers for tests (C42): every
// service comes from app.Build under one advanceable clock, so REST, MCP and
// stdio faces can be driven side by side. It is test-only and must never be
// linked into the binary (TestNoTestHelpersInBinary).
package servertest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nicolasacchi/metamusic/internal/app"
	"github.com/nicolasacchi/metamusic/internal/archivetest"
	"github.com/nicolasacchi/metamusic/internal/auth"
	"github.com/nicolasacchi/metamusic/internal/config"
	"github.com/nicolasacchi/metamusic/internal/duels"
	"github.com/nicolasacchi/metamusic/internal/duels/duelstest"
	"github.com/nicolasacchi/metamusic/internal/ears"
	"github.com/nicolasacchi/metamusic/internal/ears/earstest"
	"github.com/nicolasacchi/metamusic/internal/httpserver"
	"github.com/nicolasacchi/metamusic/internal/jobs"
	"github.com/nicolasacchi/metamusic/internal/library/librarytest"
	"github.com/nicolasacchi/metamusic/internal/mcpgen"
	"github.com/nicolasacchi/metamusic/internal/media/clip/cliptest"
	mediaserve "github.com/nicolasacchi/metamusic/internal/media/serve"
	"github.com/nicolasacchi/metamusic/internal/morning"
	"github.com/nicolasacchi/metamusic/internal/objstore/objstoretest"
	"github.com/nicolasacchi/metamusic/internal/oidc/oidctest"
	"github.com/nicolasacchi/metamusic/internal/provenance"
	"github.com/nicolasacchi/metamusic/internal/provider"
	"github.com/nicolasacchi/metamusic/internal/provider/fake"
	"github.com/nicolasacchi/metamusic/internal/provider/runpod"
	"github.com/nicolasacchi/metamusic/internal/provider/runpod/runpodtest"
	"github.com/nicolasacchi/metamusic/internal/ratelimit"
	"github.com/nicolasacchi/metamusic/internal/records"
	"github.com/nicolasacchi/metamusic/internal/spend"
	"github.com/nicolasacchi/metamusic/internal/store"
	"github.com/nicolasacchi/metamusic/internal/tape/tapetest"
	"github.com/nicolasacchi/metamusic/internal/testtools"
)

// Options tunes New; the zero value is a proxy-mode rig with an empty library.
type Options struct {
	Mode    string                // "proxy" (default) | "local"
	Fixture bool                  // librarytest.Fixture (M1 rows plus the M2a rows)
	M2c     bool                  // plus the two M2c rows of librarytest.FixtureM2c (a reference FLAC and a lossy reference); requires Fixture
	Archive *archivetest.Template // an imported synthetic archive (archivetest.SyntheticArchive), copied into the DataDir; exclusive with Fixture
	Files   bool                  // librarytest.WriteFiles: files whose sha256 match the rows
	Clock   *Clock                // nil => fixed at librarytest.FixedNow
	IDSeed  string                // deterministic UUIDv7-shaped id sequence ("" => "0190")
	Limits  ratelimit.Config      // nil => effectively unlimited
	Canary  bool                  // canary secret_key / edge_secret / ntfy_token / human username; ntfy fake server
	M2b     M2bOptions            // duels, Ears and clips (C55)

	// M3 (C86.1). Backend selects the generation backend: "none" (default) | "fake". The serverless
	// backend over runpodtest arrives with M3-B8.
	Backend string
	// AppHooks are build hooks run after every registered one (app.Options.Hooks): a test swaps a service for one built on test
	// doubles, e.g. the Desk over desktest's renderer.
	AppHooks []app.BuildHook
	// Runner starts the runner and the reconciler. The default (false) leaves them built but idle: tests drive
	// Rig.Runner.Step / Drain and Rig.Reconciler.Pass themselves, so parity rigs never run a job.
	Runner    bool
	FakeSpeed fake.Speed    // the fake backend's queue and run durations
	Caps      *spend.Caps   // global caps written before the services start (nil => the migration defaults)
	M3        bool          // plus the M3 rows of librarytest.FixtureM3; requires Fixture and M2c
	Rand      io.Reader     // confirmation tokens and instance ids; nil => SeededReader(1), identical in every rig
	Ingest    jobs.Ingester // replaces the production ingest bridge (a stub ingester)
	Fake      *fake.Options // replaces the fake backend's options entirely (adversarial switches, permissions)
	// RunPod selects the serverless backend over a runpodtest server (Backend must be "" or "runpod"): the rig
	// writes a synthetic runpod.env, points the backend at the server and arms the provider. Rig.Fake is nil.
	RunPod *RunPodOptions
	// ObjStore (BULK-R4, C399.13) starts an objstoretest TLS bucket on the rig clock, writes a synthetic r2.env for it and gives the
	// app its HTTP client, so the upload fallback is built exactly as production builds it. Rig.ObjStore is the bucket. Capability
	// `fallback` is still closed until the test opens it (Rig.OpenCaps).
	ObjStore bool
	// Pods (BULK-S1, C399.13) builds the fake pod backend `fake-pod` over a fake.PodSim: the real pods.Backend, poll route and lifecycle
	// loop, with simulated agents that poll the rig's own poll handler and upload through its own upload handlers. It needs Backend "fake".
	// Rig.Pods is the simulation; PodRound drives one deterministic round of the runner, the lifecycle and the agents. PodsOptions.API
	// replaces the simulation with the test's own pod API (the real agent as a process).
	Pods *PodsOptions
	// MorningBuilder replaces the Morning Crate's side builder (M6N-X1: morningtest.Fake, so a crate builds without a media tool run);
	// nil => the production builder.
	MorningBuilder morning.SideBuilder

	// M4a (C117.1). M4a adds the M4a rows of librarytest.FixtureM4a (an offline set of two tracks, a connector grant, a
	// Subsonic client, a bookmark and a play queue); it requires Fixture, M2c and M3 like M3 does. OIDC starts an
	// oidctest.Provider on the rig clock (clients test-claude (public), test-chatgpt (client_secret_post) and test-probe
	// (public, loopback redirect, not allow-listed); user e2e) and configures MM_OIDC_*; such a rig serves on loopback and
	// its PublicURL is exactly its own origin, so go-sdk clients can dial <PublicURL>/mcp.
	M4a  bool
	OIDC bool
	// L1 (C101.2). L1 adds librarytest.FixtureL1's rows (the mirror of the real library structure with synthetic
	// text) to the library; it requires Fixture, M2c and M3. The Reconciler is always built; Reconcile false (the
	// default) leaves it idle and the queue untouched, tests call Rig.Settle(t); true starts Run.
	L1        bool
	Reconcile bool
	// L2 (C132.2b). L2 adds librarytest.FixtureL2's rows (Records, Crates, changelogs and loudness on top of FixtureL1);
	// it requires L1. The Syncer and the tape runner are always built and idle by default: tests call Rig.Settle (which
	// drains the provenance queue and then the Syncer) and Rig.Tapes.RunOne. Sync starts both loops instead (the plan's
	// ManualSync, inverted so the zero value is the idle default, as Reconcile is). RealTape (media tier) uses the production
	// pipeline and the real flac encoder; the default is tapetest.FakePipeline and a constant encoder version.
	L2       bool
	Sync     bool
	RealTape bool
	// L2Mirror replaces L1's rows by librarytest.FixtureL2Mirror's (the acceptance mirror: 120 index Muses, 4 originals, 5 lossy
	// groups); it requires L1 and excludes L2 (the mirror holds no Record, Crate or tape).
	L2Mirror bool
	// RealTapeFLAC replaces the flac binary of a RealTape rig (a wrapper that logs its calls, say); "" => testtools' flac.
	RealTapeFLAC string
	// L3 (C146.1). L3 adds librarytest.FixtureL3's rows on top of L2 (it requires L2). RealFeatures wires the features service into
	// the Reconciler's phase B and the sounds recompute hook as serve does, so Rig.Settle computes the feature rows;
	// without it the step is the no-op and Settle changes no feature row.
	L3           bool
	RealFeatures bool
	// E2 (C162.2). E2 adds librarytest.FixtureE2's rows (golden playlist, ACE-Step takes, a draft Record) on top of L3 (it requires
	// L3). ACEStep sets MM_ACESTEP=1 (the engine and `fake-acestep` are registered by the lanes that own them; until they land
	// the flag only switches the config on and needs Backend "fake"). AdoptEngines appends an adopted row (via cli, reason "test rig")
	// to engine_adoption_log for each named engine; tests that exercise the adoption gate never use it.
	E2           bool
	ACEStep      bool
	AdoptEngines []string
	// M5 (C250). CallbackBacklogMax is MM_CALLBACK_BACKLOG_MAX; nil is the production default (6), a pointer to 0 switches the agent
	// backlog gate off.
	CallbackBacklogMax *int
	// FakeACE and FakeACEWorker (E2-INT) tune the fake-acestep backend and its simulated worker (see app.M3Options); setting
	// either builds the worker over the rig's own upload and media handlers. Both need ACEStep.
	FakeACE       *fake.Options
	FakeACEWorker *fake.SimWorkerOptions
	// T1 injects the transform service's test seams (child runner, media, ingest, resampler, fault points). The zero value is the
	// production wiring: the render child is the exec supervisor over os.Executable.
	T1 app.T1Options
	// Soundfonts and FluidsynthPath configure T1b (MM_SOUNDFONTS, MM_FLUIDSYNTH): set by Options.WithSoundfont, empty means score_render
	// and Desk auditions are unavailable, as on a server without a soundfont.
	Soundfonts     []config.Soundfont
	FluidsynthPath string
}

// RunPodOptions wires a rig to a runpodtest server. Create the server with the same Clock as Options.Clock
// when it purges finished jobs.
type RunPodOptions struct {
	Server     *runpodtest.Server
	Keys       runpodtest.KeySet
	EndpointID string // default "ep-canary-0000" (runpodtest's default)
	Disarmed   bool   // leave the provider disarmed (the production default)
	// ACEStepEndpointID, when set (with ACEStep), is written to runpod.env as RUNPOD_ACESTEP_ENDPOINT_ID so the rig builds the
	// runpod ACE-Step backend too (it shares the yue2 endpoint's jobs key); it is armed unless Disarmed.
	ACEStepEndpointID string
}

// SeededReader is a deterministic random source: two readers of one seed return the same bytes, so the
// parity rigs mint identical confirmation-token sequences.
func SeededReader(seed uint64) io.Reader {
	var k [32]byte
	binary.LittleEndian.PutUint64(k[:], seed)
	return &lockedReader{r: mrand.NewChaCha8(k)}
}

type lockedReader struct {
	mu sync.Mutex
	r  *mrand.ChaCha8
}

func (l *lockedReader) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.r.Read(p)
}

// M2bOptions tunes the M2b services of a rig.
type M2bOptions struct {
	Fixture     bool                                        // duelstest.Fixture + earstest.Fixture (+ the earstest JPEG); requires Options.Fixture
	Media       bool                                        // real ffmpeg for clips and Tier A (testtools.Require); false => cliptest/earstest fakes, no ffmpeg subprocess in the rig
	Backfill    bool                                        // run ears.Backfill after the fixture/archive is loaded (archivetest templates carry no Tier A rows)
	ClipCacheMB int64                                       // clip cache cap in MB (0 => the app default); acceptance tests use 1 to exercise eviction
	FakeClips   bool                                        // duels use cliptest.Renderer instead of the clip service (lanes without a clip service)
	SlotCoin    func() bool                                 // nil => Alternating(): false, true, false, ... created fresh per rig, so parity rigs agree
	WrapClips   func(duels.ClipRenderer) duels.ClipRenderer // optional spy between duels and its renderer (render counts)
	Override    func(*app.Services)                         // optional: replace the built Duels/Ears/Clips with test instances before the server is mounted
}

// Alternating is a slot coin that yields false, true, false, ... (one fresh sequence per call).
func Alternating() func() bool {
	var n atomic.Uint64
	return func() bool { return n.Add(1)%2 == 0 }
}

// Rig is one running server.
type Rig struct {
	URL, DataDir, BackupDir string
	Store                   *store.Store
	API                     huma.API
	Clock                   *Clock
	Services                *app.Services
	Ntfy                    *FakeNtfy

	// M3 (C86.1). Fake is the in-process backend when Options.Backend is "fake"; Runner and Reconciler are
	// built whenever a backend exists (started only with Options.Runner).
	// ObjStore is the bucket of an Options.ObjStore rig (nil otherwise).
	ObjStore *objstoretest.Server
	// Pods is the pod simulation of an Options.Pods rig (nil otherwise, and with PodsOptions.API).
	Pods       *fake.PodSim
	Fake       *fake.Backend
	Backend    provider.Backend
	Runner     *jobs.Runner
	Reconciler *jobs.Reconciler

	// OIDC is the stub provider of an Options.OIDC rig (nil otherwise).
	OIDC *oidctest.Provider
	// Provenance is the L1 Reconciler (never started unless Options.Reconcile); Settle drains it.
	Provenance *provenance.Service
	// Syncer is the L2 changelog syncer (never started unless Options.Sync); Settle drains it after the Reconciler.
	Syncer *records.Syncer
	// Tapes drives the tape runner by hand (Rig.Tapes.RunOne); Pipeline is the fake behind it unless Options.RealTape.
	Tapes    TapeRunner
	Pipeline *tapetest.FakePipeline

	edge, humanUser, mode string
	password              string
	rebuild               func(seed uint64) (*app.Services, error)
	gatedAPI              huma.API
	stdioHandler          http.Handler
}

const (
	idBase      = 0x9000
	unlimitedPM = 1e6
)

// UnlimitedLimits is the limiter configuration of a rig that sets no Options.Limits: every class (the five of M2a
// and the three of the Subsonic bridge) is effectively unlimited. Throttling tests pass Options.Limits explicitly.
func UnlimitedLimits() ratelimit.Config {
	limits := ratelimit.Config{}
	for _, c := range []ratelimit.Class{ratelimit.Agent, ratelimit.AgentHeavy, ratelimit.Human, ratelimit.HumanHeavy, ratelimit.Pair,
		ratelimit.Subsonic, ratelimit.SubsonicAuthFail, ratelimit.SubsonicAuthFailGlobal} {
		limits[c] = ratelimit.Limit{PerMinute: unlimitedPM, Burst: unlimitedPM}
	}
	return limits
}

// Synthetic key material, built at run time so no literal looks like a credential.
var (
	testKey   = strings.Repeat("0123456789abcdef", 2)
	canaryKey = "canary-" + strings.Repeat("fedcba98", 4)
)

// New starts a rig. Cleanup closes services (waiting for backups) before the
// temporary directories are removed.
func New(tb testing.TB, o Options) *Rig {
	auth.UseCheapHashForTests() // argon2id at production cost dominates suite time; production default pinned in internal/auth
	store.UseMigratedTemplateForTests()
	tb.Helper()
	ctx := context.Background()
	mode := o.Mode
	if mode == "" {
		mode = "proxy"
	}
	if mode != "proxy" && mode != "local" {
		tb.Fatalf("servertest: unknown mode %q", mode)
	}
	clock := o.Clock
	if clock == nil {
		clock = NewClock(librarytest.FixedNow)
	}
	root := tb.TempDir()
	r := &Rig{
		DataDir: filepath.Join(root, "data"), BackupDir: filepath.Join(root, "backup"),
		Clock: clock, edge: "edge", humanUser: "alice", mode: mode, password: "correct horse battery staple",
	}
	for _, d := range []string{r.DataDir, r.BackupDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			tb.Fatal(err)
		}
	}
	key := []byte(testKey)
	sec := config.Secrets{Key: key, EdgeSecret: r.edge}
	if o.Canary {
		key = []byte(canaryKey)
		r.edge, r.humanUser = "canary-edge-secret", "canary-human"
		sec = config.Secrets{Key: key, EdgeSecret: r.edge, NtfyToken: "canary-ntfy-token"} //nolint:gosec // synthetic canary for leak tests
		r.Ntfy = newFakeNtfy(tb)
	}
	cfg := config.Config{
		Addr: "127.0.0.1:8080", PublicURL: "http://mm.example.com", AuthMode: mode,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Users:          r.users(mode),
		DataDir:        r.DataDir, SecretsDir: filepath.Join(root, "secrets"), BackupDir: r.BackupDir,
		BackupAt: "off", FFmpeg: "ffmpeg", FLAC: "flac", Metaflac: "metaflac", RateScale: 1,
		// M3 defaults (C68)
		Backend: config.BackendNone, Runner: true, JobMaxRuntime: 15 * time.Minute, KillSlackS: 15, JobTTL: 2 * time.Hour,
		ColdStartS: 180, PriceMarginPPM: 100_000, BillingLag: 6 * time.Hour, ResidualHold: 48 * time.Hour,
		// T1 defaults (C200): the transform service is built, its operations answer 501 until their lanes land
		TransformEnabled: true, TransformQueueMax: 6, TransformMaxCPUS: 600, TransformMaxOutS: 900, TransformMaxMemMB: 1024,
		TransformAgentDailyCPUS: 1800, TransformHumanDailyCPUS: 14400,
		// M5 default (C250): the agent callback backlog gate is on, as config.Load leaves it
		CallbackBacklogMax: 6,
		Soundfonts:         o.Soundfonts, FluidsynthPath: o.FluidsynthPath,
	}
	if o.CallbackBacklogMax != nil {
		cfg.CallbackBacklogMax = *o.CallbackBacklogMax
	}
	if o.ACEStep {
		if o.Backend != "fake" && o.RunPod == nil {
			tb.Fatal("servertest: ACEStep needs Backend fake (or RunPod)")
		}
		cfg.ACEStep, cfg.ACEStepColdStartS, cfg.ACEStepMaxRuntime = true, 300, 15*time.Minute
		cfg.ACEStepTasks, cfg.ACEStepPools = []string{"turbo"}, []string{"AMPERE_24", "ADA_24"}
		if o.RunPod != nil && o.RunPod.ACEStepEndpointID != "" {
			cfg.ACEStepColdStartS = cfg.ColdStartS // runpodtest serves one endpoint shape (scaler value cold start + 60) for both ids
		}
	}
	switch o.Backend {
	case "", "none":
		if o.RunPod != nil {
			cfg.Backend = config.BackendRunPod
		}
	case "fake":
		cfg.Backend = config.BackendFake
	case "runpod":
		if o.RunPod == nil {
			tb.Fatal("servertest: Backend runpod needs Options.RunPod")
		}
		cfg.Backend = config.BackendRunPod
	default:
		tb.Fatalf("servertest: unknown backend %q (the serverless backend over runpodtest arrives with M3-B8)", o.Backend)
	}
	if r.Ntfy != nil {
		cfg.NtfyURL = r.Ntfy.URL + "/mm-test"
	}
	// M4a OIDC rig: serve on loopback and publish exactly that origin (go-sdk refuses metadata URLs that are neither
	// https nor loopback and needs the metadata's resource to equal the URL it dialled), then start the stub provider.
	// The rig of the real pod agent does the same: the agent dials the links the app signs with PublicURL.
	var unstarted *httptest.Server
	if o.OIDC || (o.Pods != nil && o.Pods.API != nil) {
		unstarted = httptest.NewUnstartedServer(nil)
		cfg.PublicURL = "http://" + unstarted.Listener.Addr().String()
		tb.Cleanup(func() {
			if unstarted.Config.Handler == nil { // never started (the test failed during setup)
				_ = unstarted.Listener.Close()
			}
		})
	}
	if o.OIDC {
		r.OIDC = startOIDC(tb, &cfg, clock)
	}

	if o.Archive != nil {
		if o.Fixture || o.Files {
			tb.Fatal("servertest: Archive is exclusive with Fixture and Files")
		}
		o.Archive.CopyTo(tb, r.DataDir)
	}
	dbPath := filepath.Join(r.DataDir, "metamusic.db")
	seeded := false
	if o.Fixture && clock.Now().Equal(librarytest.FixedNow) {
		seeded = seedFixtureDB(tb, dbPath)
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	r.Store = st
	tb.Cleanup(func() { _ = st.Close() })
	if o.Fixture && !seeded {
		librarytest.Fixture(tb, st, clock.Now())
	}
	if o.M2c {
		if !o.Fixture {
			tb.Fatal("servertest: M2c requires Fixture")
		}
		librarytest.ApplyM2c(tb, st, clock.Now())
	}
	if o.M3 {
		if !o.Fixture || !o.M2c {
			tb.Fatal("servertest: M3 requires Fixture and M2c")
		}
		librarytest.ApplyM3(tb, st, clock.Now())
	}
	if o.M4a {
		if !o.Fixture || !o.M2c || !o.M3 {
			tb.Fatal("servertest: M4a requires Fixture, M2c and M3")
		}
		librarytest.ApplyM4a(tb, st, clock.Now())
	}
	if o.L1 {
		if !o.Fixture || !o.M2c || !o.M3 {
			tb.Fatal("servertest: L1 requires Fixture, M2c and M3")
		}
		if o.L2Mirror {
			librarytest.ApplyL2Mirror(tb, st, clock.Now())
		} else {
			librarytest.ApplyL1(tb, st, clock.Now())
		}
	}
	if o.L2 {
		if o.L2Mirror {
			tb.Fatal("servertest: L2Mirror excludes L2")
		}
		if !o.L1 {
			tb.Fatal("servertest: L2 requires L1")
		}
		librarytest.ApplyL2(tb, st, clock.Now())
	}
	var l3info librarytest.L3Info
	if o.L3 {
		if !o.L2 {
			tb.Fatal("servertest: L3 requires L2")
		}
		l3info = librarytest.ApplyL3(tb, st, clock.Now())
	}
	if o.E2 {
		if !o.L3 {
			tb.Fatal("servertest: E2 requires L3")
		}
		librarytest.ApplyE2(tb, st, clock.Now(), l3info)
	}
	for _, e := range o.AdoptEngines {
		if _, err := st.W.Exec(`INSERT INTO engine_adoption_log(engine,state,via,env_ids,changed_by,changed_at,reason) VALUES(?,'adopted','cli','[]','system:test',?,'test rig')`,
			e, store.FormatTime(clock.Now())); err != nil {
			tb.Fatal(err)
		}
	}
	if o.Caps != nil {
		c := o.Caps
		if _, err := st.W.Exec(`UPDATE spend_caps SET monthly_micro_usd=?, batch_micro_usd=?, human_daily_micro_usd=?, agent_daily_micro_usd=?, auto_approve_takes=?, auto_approve_micro_usd=?, updated_by='system:test', updated_at=? WHERE id = 1`,
			int64(c.MonthlyMicro), int64(c.BatchMicro), int64(c.HumanDailyMicro), int64(c.AgentDailyMicro), c.AutoApproveTakes, int64(c.AutoApproveMicro), store.FormatTime(clock.Now())); err != nil {
			tb.Fatal(err)
		}
	}
	if o.Files {
		librarytest.WriteFiles(tb, r.DataDir)
	}
	dataRoot, err := os.OpenRoot(r.DataDir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = dataRoot.Close() })
	if o.M2b.Fixture {
		if !o.Fixture {
			tb.Fatal("servertest: M2b.Fixture requires Fixture")
		}
		applyM2bFixture(tb, st, dataRoot, r.DataDir, clock.Now())
	}

	limits := o.Limits
	if limits == nil {
		limits = UnlimitedLimits()
	}
	ao := app.Options{
		Now: clock.Now, NewID: idSequence(o.IDSeed), Limits: limits, Version: "v-test", Commit: "abc123",
		Probe:          &mediaserve.Object{RelPath: "derived/probe/probe-v1.flac", ContentType: "audio/flac", ETag: strings.Repeat("ab", 32)},
		SlotCoin:       o.M2b.SlotCoin,
		Rand:           o.Rand,
		M3:             app.M3Options{Clock: clock, Ingest: o.Ingest, Fake: o.Fake},
		L3:             app.L3Options{RealFeatures: o.RealFeatures},
		T1:             o.T1,
		Hooks:          o.AppHooks,
		MorningBuilder: o.MorningBuilder,
		// M4a: no real waiting after a failed Subsonic authentication; the OIDC verifier uses a plain client (loopback).
		M4a: app.M4aOptions{SubsonicSleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }},
	}
	if o.OIDC {
		ao.M4a.OIDCClient = &http.Client{}
	}
	if o.RealTape {
		testtools.Require(tb, "ffmpeg", "flac")
		cfg.FFmpeg, cfg.FLAC = testtools.Tools().FFmpeg, testtools.Tools().FLAC
		if o.RealTapeFLAC != "" {
			cfg.FLAC = o.RealTapeFLAC
		}
	} else {
		// No rig spawns a process for the encoder version, and the tape pipeline renders no audio.
		fv := "flac 1.5.0 (tapetest)"
		ao.L2.FlacVersion = &fv
		r.Pipeline = tapetest.NewFakePipeline(tb.TempDir())
		ao.L2.Pipeline = r.Pipeline
	}
	if ao.Rand == nil {
		ao.Rand = SeededReader(1)
	}
	if o.Fake == nil {
		ao.M3.Fake = &fake.Options{Speed: o.FakeSpeed}
	}
	ao.M3.FakeACE, ao.M3.FakeACEWorker = o.FakeACE, o.FakeACEWorker
	if rp := o.RunPod; rp != nil {
		ep := rp.EndpointID
		if ep == "" {
			ep = "ep-canary-0000"
		}
		env := "RUNPOD_JOBS_KEY=" + rp.Keys.Jobs + "\nRUNPOD_READ_KEY=" + rp.Keys.Read + "\nRUNPOD_WRITE_KEY=" + rp.Keys.Write + "\nRUNPOD_ENDPOINT_ID=" + ep + "\n"
		if rp.ACEStepEndpointID != "" {
			env += "RUNPOD_ACESTEP_ENDPOINT_ID=" + rp.ACEStepEndpointID + "\n"
		}
		if err := os.MkdirAll(cfg.SecretsDir, 0o700); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg.SecretsDir, "runpod.env"), []byte(env), 0o600); err != nil {
			tb.Fatal(err)
		}
		ao.M3.RunPod = &runpod.BackendOptions{MgmtBase: rp.Server.URL, JobsBase: rp.Server.URL}
	}
	if o.ObjStore {
		bkt := objstoretest.NewTLS(tb)
		bkt.UseClock(clock.Now)
		bc := bkt.Config()
		env := "R2_ENDPOINT=" + bc.Endpoint + "\nR2_BUCKET=" + bc.Bucket + "\nR2_ACCESS_KEY_ID=" + bc.AccessKeyID + "\nR2_SECRET_ACCESS_KEY=" + bc.SecretAccessKey + "\nR2_REGION=" + bc.Region + "\n"
		if err := os.MkdirAll(cfg.SecretsDir, 0o700); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg.SecretsDir, "r2.env"), []byte(env), 0o600); err != nil {
			tb.Fatal(err)
		}
		ao.FallbackHTTP, r.ObjStore = bkt.HTTPClient(), bkt
	}
	if o.Pods != nil {
		r.Pods = configurePods(tb, o, &cfg, &ao, st, clock)
	}
	if ao.SlotCoin == nil {
		ao.SlotCoin = Alternating()
	}
	cfg.ClipCacheMB = o.M2b.ClipCacheMB
	if o.M2b.Media {
		testtools.Require(tb, "ffmpeg")
		cfg.FFmpeg = testtools.Tools().FFmpeg
	} else {
		ao.Media = &app.MediaOptions{Window: cliptest.NewAnalyzer(), Render: cliptest.Render, TierA: earstest.NewTierA()}
	}
	if o.M2b.FakeClips || o.M2b.WrapClips != nil {
		ao.DuelClips = func(built duels.ClipRenderer) duels.ClipRenderer {
			if o.M2b.FakeClips {
				built = cliptest.NewRenderer()
			}
			if o.M2b.WrapClips != nil {
				built = o.M2b.WrapClips(built)
			}
			return built
		}
	}
	svc, err := app.Build(ctx, cfg, sec, st, dataRoot, ao)
	if err != nil {
		tb.Fatal(err)
	}
	if o.M2b.Override != nil {
		o.M2b.Override(svc)
		svc.Deps.Duels, svc.Deps.Ears, svc.Deps.Clips = svc.Duels, svc.Ears, svc.Clips
		svc.Server.Duels, svc.Server.Ears, svc.Server.Clips = svc.Duels, svc.Ears, svc.Clips
	}
	r.Services = svc
	if r.Pods != nil {
		attachPods(tb, o.Pods, r.Pods, svc, clock)
	}
	if svc.OIDC != nil { // C105 eager fetch: logs error codes only, never blocks or fails the rig
		pctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); svc.OIDC.Prefetch(pctx) }()
		tb.Cleanup(func() { cancel(); <-done })
	}
	r.rebuild = func(seed uint64) (*app.Services, error) {
		ao2 := ao
		ao2.Rand = SeededReader(seed)
		ao2.L1.Owner = fmt.Sprintf("settler-%d", seed) // a second process settles under its own lease owner
		ao2.M3.Backend = svc.Backend                   // the provider outlives the process: the same backend instance
		return app.Build(ctx, cfg, sec, st, dataRoot, ao2)
	}
	if o.RunPod != nil && !o.RunPod.Disarmed {
		if _, err := st.W.ExecContext(ctx, `UPDATE provider_state SET armed = 1, changed_by = 'system:test' WHERE backend = ?`, provider.BackendRunPod); err != nil {
			tb.Fatal(err)
		}
		if o.RunPod.ACEStepEndpointID != "" {
			if _, err := st.W.ExecContext(ctx, `UPDATE provider_state SET armed = 1, changed_by = 'system:test' WHERE backend = ?`, provider.BackendRunPodACEStep); err != nil {
				tb.Fatal(err)
			}
		}
	}
	r.Fake, r.Backend, r.Runner, r.Reconciler = svc.Fake, svc.Backend, svc.Runner, svc.Reconciler
	if o.Runner {
		if svc.Runner == nil {
			tb.Fatal("servertest: Runner needs a backend")
		}
		rctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = svc.Runner.Run(rctx) }()
		go func() { defer wg.Done(); _ = svc.Reconciler.Run(rctx) }()
		tb.Cleanup(func() { cancel(); wg.Wait() })
	}
	r.Provenance = svc.Provenance
	r.Syncer, r.Tapes = svc.Syncer, TapeRunner{svc: svc.Tapes}
	if o.Sync {
		rctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); svc.Syncer.Run(rctx) }()
		go func() { defer wg.Done(); svc.Tapes.Run(rctx) }()
		tb.Cleanup(func() { cancel(); wg.Wait() })
	}
	if o.Reconcile {
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); svc.Provenance.Run(rctx) }()
		tb.Cleanup(func() { cancel(); <-done })
	}
	if o.M2b.Backfill {
		if _, err := svc.Ears.Backfill(ctx, ears.BackfillOptions{}); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			tb.Fatalf("servertest: ears backfill: %v", err)
		}
	}
	// Close runs before the store and the directories go away (LIFO).
	tb.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		if err := svc.Close(cctx); err != nil {
			tb.Errorf("servertest: closing services: %v", err)
		}
	})

	opts := svc.Server
	opts.SPA = fstest.MapFS{"index.html": {Data: []byte("x")}}
	opts.MCPFactory = func(a huma.API, inner http.Handler) (http.Handler, error) {
		r.API = a
		// Built on the first MCP request: marshalling the whole OpenAPI document per rig is
		// the most expensive part of setup under -race and most tests never touch /mcp.
		var (
			once sync.Once
			mh   http.Handler
			merr error
		)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			once.Do(func() {
				s, err := mcpgen.NewServer(a, inner, "v-test")
				if err != nil {
					merr = err
					return
				}
				mh = mcpgen.Handler(s)
			})
			if merr != nil {
				tb.Errorf("servertest: building MCP server: %v", merr)
				http.Error(w, "mcp unavailable", http.StatusInternalServerError)
				return
			}
			mh.ServeHTTP(w, req)
		}), nil
	}
	h, err := httpserver.New(opts)
	if err != nil {
		tb.Fatal(err)
	}
	var srv *httptest.Server
	if unstarted != nil {
		unstarted.Config.Handler = h
		unstarted.Start()
		srv = unstarted
	} else {
		srv = httptest.NewServer(h)
	}
	tb.Cleanup(srv.Close)
	r.URL = srv.URL
	return r
}

// idSequence returns a deterministic UUIDv7-shaped id generator.
func idSequence(seed string) func() string {
	if seed == "" {
		seed = "0190"
	}
	var n atomic.Uint64
	n.Store(idBase)
	return func() string {
		return fmt.Sprintf("%s0000-0000-7000-8000-%012x", seed, n.Add(1))
	}
}

// NewProcess builds a second set of services over the rig's store, data directory and backend, as a restarted
// server process would: its own runner instance (a different owner id, from seed) and reconciler, nothing
// started. Close runs at test cleanup. The first process's runner is not stopped: leave it idle (Options.Runner
// false) and let its lease lapse by advancing the clock.
func (r *Rig) NewProcess(tb testing.TB, seed uint64) *app.Services {
	tb.Helper()
	if r.rebuild == nil {
		tb.Fatal("servertest: NewProcess before New returned")
	}
	svc, err := r.rebuild(seed)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := svc.Close(cctx); err != nil {
			tb.Errorf("servertest: closing the second process: %v", err)
		}
	})
	return svc
}

// Fixed rig users (U1): the Owner is Rig.Human's user ("alice", or the canary name); bob and carol are always configured as
// Editor and Listener in proxy mode, so User can hand out their clients. Role maps are fixed at startup, as in production.
const (
	UserEditor   = "bob"
	UserListener = "carol"
)

func (r *Rig) users(mode string) map[string]config.Role {
	u := map[string]config.Role{r.humanUser: config.RoleOwner}
	if mode == "proxy" {
		u[UserEditor], u[UserListener] = config.RoleEditor, config.RoleListener
	}
	return u
}

// User is a REST client for a configured non-Owner user, through the proxy headers like Human. Only bob (editor) and carol
// (listener) exist, and only in proxy mode; asking for another name or role fails the test (the role map is fixed at startup).
func (r *Rig) User(tb testing.TB, name string, role config.Role) *Client {
	tb.Helper()
	if want, ok := r.users(r.mode)[name]; !ok || want != role {
		tb.Fatalf("servertest: user %q is not configured as %s in a %s-mode rig", name, role, r.mode)
	}
	return newClient(r.URL, http.Header{"Remote-User": {name}, "X-Mm-Edge": {r.edge}}, false)
}

// Human is a REST client for the operator: proxy headers in proxy mode, a
// logged-in session cookie that has just stepped up in local mode (see StepUp).
func (r *Rig) Human(tb testing.TB) *Client {
	tb.Helper()
	if r.mode == "proxy" {
		return newClient(r.URL, http.Header{"Remote-User": {r.humanUser}, "X-Mm-Edge": {r.edge}}, false)
	}
	if err := r.Services.Local.SetPassword(context.Background(), r.humanUser, r.password); err != nil {
		tb.Fatal(err)
	}
	c := newClient(r.URL, http.Header{}, true)
	form := url.Values{"username": {r.humanUser}, "password": {r.password}}.Encode()
	resp := c.Do(tb, "POST", "/auth/login", form, "Content-Type", "application/x-www-form-urlencoded")
	if resp.Status != http.StatusSeeOther {
		tb.Fatalf("servertest: local login: status %d", resp.Status)
	}
	r.StepUp(tb, c)
	return c
}

// Agent creates a token with scopes (default read) and returns a bearer client
// and the token id.
func (r *Rig) Agent(tb testing.TB, scopes ...auth.Scope) (*Client, string) {
	tb.Helper()
	tok, id := r.token(tb, scopes)
	return newClient(r.URL, http.Header{"Authorization": {"Bearer " + tok}}, false), id
}

func (r *Rig) token(tb testing.TB, scopes []auth.Scope) (string, string) {
	tb.Helper()
	if len(scopes) == 0 {
		scopes = []auth.Scope{auth.ScopeRead}
	}
	tok, id, err := r.Services.Tokens.Create(context.Background(), "agent-1", scopes)
	if err != nil {
		tb.Fatal(err)
	}
	return tok, id
}

type bearerRT struct{ tok string }

func (b bearerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(req)
}

// MCP connects a streamable-HTTP MCP client authenticated by a new token.
func (r *Rig) MCP(tb testing.TB, scopes ...auth.Scope) *mcp.ClientSession {
	tb.Helper()
	tok, _ := r.token(tb, scopes)
	c := mcp.NewClient(&mcp.Implementation{Name: "servertest", Version: "0"}, nil)
	sess, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: r.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerRT{tok}}, MaxRetries: -1,
	}, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = sess.Close() })
	return sess
}

// Stdio connects an in-memory MCP client to NewStdioServer, as mcp-stdio runs
// it, authenticated by a new token (verified before every call).
func (r *Rig) Stdio(tb testing.TB, scopes ...auth.Scope) *mcp.ClientSession {
	tb.Helper()
	tok, _ := r.token(tb, scopes)
	if r.gatedAPI == nil {
		r.gatedAPI, r.stdioHandler = r.Services.Gated()
	}
	srv, err := mcpgen.NewStdioServer(r.gatedAPI, r.stdioHandler, mcpgen.StdioOptions{
		Principal: func(ctx context.Context) (auth.Principal, error) { return r.Services.Tokens.Verify(ctx, tok) },
		Version:   "v-test",
	})
	if err != nil {
		tb.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = ss.Close() })
	sess, err := mcp.NewClient(&mcp.Implementation{Name: "servertest", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = sess.Close() })
	return sess
}

var (
	fixtureDBOnce  sync.Once
	fixtureDBImage []byte
)

// seedFixtureDB writes a database holding librarytest.Fixture at librarytest.FixedNow to path,
// built once per process (the fixture is deterministic), so rigs do not replay hundreds of
// inserts each. It reports false if the image is unavailable, in which case the caller inserts
// the fixture itself.
func seedFixtureDB(tb testing.TB, path string) bool {
	tb.Helper()
	fixtureDBOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mm-servertest-fixture-")
		if err != nil {
			return
		}
		defer func() { _ = os.RemoveAll(dir) }()
		p := filepath.Join(dir, "metamusic.db")
		st, err := store.Open(context.Background(), p)
		if err != nil {
			return
		}
		librarytest.Fixture(tb, st, librarytest.FixedNow)
		if _, err := st.W.ExecContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			_ = st.Close()
			return
		}
		if err := st.Close(); err != nil {
			return
		}
		fixtureDBImage, _ = os.ReadFile(p) //nolint:gosec // our own temp dir
	})
	if fixtureDBImage == nil {
		return false
	}
	if err := os.WriteFile(path, fixtureDBImage, 0o600); err != nil {
		tb.Fatal(err)
	}
	return true
}

// applyM2bFixture adds the duels and Ears fixture rows on top of librarytest.Fixture.
func applyM2bFixture(tb testing.TB, st *store.Store, data *os.Root, dataDir string, now time.Time) {
	tb.Helper()
	duelstest.Fixture(tb, st, dataDir, librarytest.Fixtures{}, now, nil)
	earstest.Fixture(tb, st, data, librarytest.Fixtures{}, now)
}

// Settle seeds the Sound taxonomy as serve does at startup, drains the Reconciler queue, sweeps, and returns the
// report. It fails the test on an error; rigs never start Run unless Options.Reconcile is set, so tests that need the
// derived rows call it after the fixture or after a write.
func (r *Rig) Settle(tb testing.TB) provenance.Report {
	tb.Helper()
	if err := r.Services.Sounds.EnsureSeed(context.Background()); err != nil {
		tb.Fatalf("servertest: taxonomy seed: %v", err)
	}
	rep, err := r.Provenance.Settle(context.Background())
	if err != nil {
		tb.Fatalf("servertest: settle: %v", err)
	}
	if err := r.Provenance.Sweep(context.Background()); err != nil {
		tb.Fatalf("servertest: sweep: %v", err)
	}
	// The Record changelog follows the Picks the Reconciler just derived (C132.2b).
	if _, err := r.Syncer.Settle(context.Background()); err != nil {
		tb.Fatalf("servertest: records sync: %v", err)
	}
	return rep
}
