package generation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/nicolasacchi/metamusic/internal/auth"
	"github.com/nicolasacchi/metamusic/internal/engine"
	"github.com/nicolasacchi/metamusic/internal/library"
	"github.com/nicolasacchi/metamusic/internal/lineage"
	"github.com/nicolasacchi/metamusic/internal/money"
	"github.com/nicolasacchi/metamusic/internal/provider"
	"github.com/nicolasacchi/metamusic/internal/spend"
	"github.com/nicolasacchi/metamusic/internal/store"
)

// fakeQuote is the price and endpoint of the fake backend before the reconciler has cached its Quote: the
// fake is always enabled (C68), so an estimate must work from the first request.
func fakeQuote() provider.Quote {
	idle := 20
	return provider.Quote{Backend: provider.BackendFake, ListPricePPH: 690_000, Pools: []string{"fake"},
		GPUClasses: []string{"A5000", "RTX 3090", "RTX 4090"}, Endpoint: provider.EndpointConfig{WorkersMax: 2, IdleTimeoutS: &idle}}
}

// fakeACEQuote is the same for the fake ACE-Step backend; its GPU classes are the ones the engine_rtf seed knows, so the fake
// is estimable from the first request as well.
func fakeACEQuote() provider.Quote {
	q := fakeQuote()
	q.Backend, q.GPUClasses = provider.BackendFakeACEStep, []string{"A5000", "RTX 4090"}
	return q
}

// quoteBase resolves the provider quote of an estimate from local facts only: price, workers and idle time, with the cold
// start and maximum runtime of the routed backend. The RTF is the caller's.
func (s *Service) quoteBase(st provider.State, fake provider.Quote, coldStartS, maxRuntimeS int) (spend.QuoteParams, provider.Quote, error) {
	pq := fake
	switch {
	case st.Quote != nil:
		pq = *st.Quote
	case st.Mode != provider.ModeFake:
		return spend.QuoteParams{}, pq, disabledErr(provider.ReasonQuoteStale)
	}
	price := spend.EffectivePrice(pq, s.o.PriceMarginPPM)
	if price <= 0 {
		return spend.QuoteParams{}, pq, disabledErr(provider.ReasonCatalogUnreadable)
	}
	if pq.Endpoint.WorkersMax < 1 {
		return spend.QuoteParams{}, pq, disabledErr(provider.ReasonEndpointInactive)
	}
	if pq.Endpoint.IdleTimeoutS == nil {
		return spend.QuoteParams{}, pq, disabledErr(provider.ReasonEndpointConfig)
	}
	return spend.QuoteParams{PricePPH: price, ColdStartS: coldStartS, IdleS: *pq.Endpoint.IdleTimeoutS,
		WorkersMax: pq.Endpoint.WorkersMax, MaxRuntimeS: maxRuntimeS, KillSlackS: spend.StopSlackS(s.o.KillSlackS)}, pq, nil
}

// quoteInputs resolves the provider quote of a yue2 estimate from local facts only.
func (s *Service) quoteInputs(ctx context.Context, q lineage.Querier, st provider.State) (spend.QuoteParams, provider.Quote, error) {
	qp, pq, err := s.quoteBase(st, fakeQuote(), s.o.ColdStartS, int(s.o.MaxRuntime/time.Second))
	if err != nil {
		return spend.QuoteParams{}, pq, err
	}
	rtf, ok, err := s.o.Spend.RTFMilli(ctx, q, pq.GPUClasses)
	if err != nil {
		return spend.QuoteParams{}, pq, fmt.Errorf("generation: rtf: %w", err)
	}
	if !ok {
		rtf = spend.DefaultRTFMilli
	}
	qp.RTFMilli = rtf
	return qp, pq, nil
}

func principalKind(p auth.Principal) string {
	if p.IsAgent() {
		return "agent"
	}
	return "human"
}

// Estimate expands items into takes, costs them and stores the frozen estimate (C71, C72.1, C72.2). It
// reads only local state: zero backend calls.
func (s *Service) Estimate(ctx context.Context, p auth.Principal, in EstimateIn) (Estimate, error) {
	return s.estimate(ctx, p, in, false)
}

// estimate is the one body behind Estimate and Preview; a preview stops before the token, the row and anything else it would write.
func (s *Service) estimate(ctx context.Context, p auth.Principal, in EstimateIn, preview bool) (Estimate, error) {
	if err := s.ready(); err != nil {
		return Estimate{}, err
	}
	if in.MandateID != "" && s.mandates == nil {
		return Estimate{}, mandatesUnavailable()
	}
	if err := s.ingestReady(); err != nil {
		return Estimate{}, err
	}
	if err := analyzeBatchShape(in); err != nil { // analyze items stand alone, on yue2 (C340.1)
		return Estimate{}, err
	}
	name := in.Engine
	if name == "" {
		name = DefaultEngine
	}
	if _, ok := s.o.Engines[name]; !ok {
		return Estimate{}, perr(http.StatusUnprocessableEntity, "VALIDATION_FAILED", "unknown engine", map[string]any{"field": "engine"})
	}
	if len(in.Items) == 0 {
		return Estimate{}, perr(http.StatusUnprocessableEntity, "VALIDATION_FAILED", "items is required", map[string]any{"field": "items"})
	}
	if len(in.Items) > MaxItems {
		return Estimate{}, tooLarge(0, len(in.Items))
	}
	via := in.Via
	if via == "" || (via == spend.ViaHumanCreate && !p.IsOwner()) || in.MandateID != "" { // C310.1: only the Owner has the human path; a mandate batch is always api
		via = spend.ViaAPI
	}
	// song_pr items name their base through the stored patch: resolve it first so the batch engine derives from that base like
	// from any variant (patches are yue2-only, propose refuses other bases)
	items, patches, err := s.resolvePatches(ctx, s.o.Store.R, in.Items)
	if err != nil {
		return Estimate{}, err
	}
	in.Items = items
	// E2: one engine per batch (D-E2-13), its adoption (D-E2-15) and its routed backend (C151.3); for yue2 this is the M3 gate.
	name, err = s.batchEngine(ctx, in, name)
	if err != nil {
		return Estimate{}, err
	}
	eng, ok := s.o.Engines[name]
	if !ok {
		return Estimate{}, s.unknownEngine(name)
	}
	eng, canary := s.canaryEngine(ctx, s.o.Store.R, eng, in.Items) // MM_ACESTEP_CANARY_CAPS: canary batches only
	if _, ok := engine.CodecOf(eng); !ok {                         // an engine without a recipe codec cannot be planned at all (C163)
		return Estimate{}, perr(http.StatusUnprocessableEntity, "VALIDATION_FAILED", "engine has no recipe codec", map[string]any{"field": "engine", "engine": name})
	}
	if err := s.admit(ctx, s.o.Store.R, name, in.TrialID); err != nil {
		return Estimate{}, err
	}
	requested, err := s.podBackendFor(name, in) // the canary option names a pod backend itself (BULK-P6)
	if err != nil {
		return Estimate{}, err
	}
	st, be, err := s.routeGate(ctx, name, requested)
	if err != nil {
		return Estimate{}, err
	}
	if !st.Enabled {
		return Estimate{}, disabledBackendErr(name, st)
	}
	pod, err := s.podStart(ctx, p, in, st, be) // nil unless routed to a pod backend (C398.1)
	if err != nil {
		return Estimate{}, err
	}
	for i, it := range in.Items {
		if err := validateItem(i, it, eng); err != nil {
			return Estimate{}, err
		}
	}
	total := 0
	for _, it := range in.Items {
		total += itemTakeCount(it)
	}
	if err := pod.takeLimit(total); err != nil { // the 50-take limit, or the pod window (C398.1)
		return Estimate{}, err
	}
	plans, err := s.resolvePlans(ctx, s.o.Store.R, in.Items) // render_plan: the Desk plans; nil, and no read, for any other estimate
	if err != nil {
		return Estimate{}, err
	}
	planMothers := deskMothers(in.Items, plans) // a plan's base take is the mother of its render
	if err := s.checkMothers(ctx, append(slices.Clone(in.Items), planMothers...)); err != nil {
		return Estimate{}, err
	}
	var parents []string
	for _, it := range append(slices.Clone(in.Items), planMothers...) {
		if it.Mode != lineage.ModePlanSeeds { // a plan job makes no take, so it adds nothing to a root's backlog
			parents = append(parents, mothers(it)...)
		}
	}
	if err := s.gateBacklog(ctx, s.o.Store.R, p, parents); err != nil {
		return Estimate{}, err
	}
	pl := &planner{s: s, ctx: ctx, q: s.o.Store.R, eng: eng, backend: st.Backend, engName: name, ace: name != DefaultEngine, trial: in.TrialID,
		ids: map[string]bool{}, planned: map[string][]int64{}, renders: map[string]int{}, tracks: map[string]trackInfo{}, drafts: map[string]draftInfo{},
		reused: map[string]bool{}, refs: map[string]library.TrackRef{}, e2: map[int]*takeE2{}, patches: patches, canary: canary, plans: plans}
	if err := pl.loadInFlight(); err != nil {
		return Estimate{}, err
	}
	if err := pl.loadDrafts(in.Items); err != nil {
		return Estimate{}, err
	}
	if err := pl.expandAll(in.Items); err != nil {
		return Estimate{}, err
	}
	// a plan_seeds item counts as one take before expansion; its real jobs are counted here, against the batch's backend limit
	// (takeLimit: 50 for every backend but a pod, the pod window for a pod batch; a nil pod estimate is the 50-take limit)
	if err := pod.takeLimit(len(pl.takes)); err != nil {
		return Estimate{}, err
	}
	pl.markV2Canary()
	if pod != nil {
		if err := pod.plan(pl.takes); err != nil { // generate takes only; their needs gain agent (A2)
			return Estimate{}, err
		}
	}
	ears, err := s.resolveEars(ctx, pl, st, pod, in.TierB) // the listening check: spec, needs and budget of the takes that have one (C339.3)
	if err != nil {
		return Estimate{}, err
	}
	if err := s.requireCaps(ctx, s.o.Store.R, st, batchNeeds(pl.takes)); err != nil { // before anything is quoted, stored or reserved (C322.5)
		return Estimate{}, err
	}
	var qp spend.QuoteParams
	var pq provider.Quote
	var takes []spend.TakeIn
	switch {
	case pod != nil:
		qp, pq, takes, err = s.podQuoteInputs(ctx, pl, st, pod, ears)
	case pl.ace:
		qp, pq, takes, err = s.quoteACE(ctx, pl, st, be)
	default:
		qp, pq, err = s.quoteInputs(ctx, s.o.Store.R, st)
		takes = make([]spend.TakeIn, len(pl.takes))
		for i, t := range pl.takes {
			takes[i] = pl.quoteTakeIn(i, t, ears)
		}
	}
	if err != nil {
		return Estimate{}, err
	}
	if err := pl.analyzeFits(qp); err != nil {
		return Estimate{}, err
	}
	var bq spend.BatchQuote
	if pod != nil {
		bq, err = pod.price(qp, pq, takes) // QuotePod: boot, idle window and the per-pod overhead (C393.1)
		if err != nil {
			return Estimate{}, err
		}
	} else {
		bq = spend.QuoteTakes(qp, takes)
	}
	for i, t := range pl.takes {
		c := bq.Takes[i]
		t.ExpectedS, t.TimeoutS = c.ExpectedS, c.TimeoutS
		t.ExpectedMicroUSD, t.TakeMicroUSD, t.MaxMicroUSD = int64(c.ExpectedMicro), int64(c.TakeMicro), int64(c.MaxMicro)
		t.OverheadMicroUSD = int64(bq.AttemptOverheadMicro)
	}
	if pl.ace {
		if err := pl.refuseOverRuntime(takes, bq, qp.MaxRuntimeS); err != nil {
			return Estimate{}, err
		}
	}

	caps, err := s.o.Spend.LoadCaps(ctx, s.o.Store.R)
	if err != nil {
		return Estimate{}, err
	}
	tok, err := s.o.Spend.TokenLimitsFor(ctx, s.o.Store.R, p.Key())
	if err != nil {
		return Estimate{}, err
	}
	now := s.o.Now()
	u, err := s.o.Spend.Usage(ctx, s.o.Store.R, p.Key(), now)
	if err != nil {
		return Estimate{}, err
	}
	daily := spend.PrincipalDaily(p, tok, caps)
	fit := budgetFit(u, caps, daily, bq.CeilingMicro, bq.MaxMicro)
	need := deskRenderNeed(p, via, spend.NeedsApproval(p, via, len(pl.takes), bq.CeilingMicro, tok, caps), anyPlanRender(pl.takes))
	cover, err := s.coverEstimate(ctx, p, in, name, pl.takes, bq.CeilingMicro, preview) // caps were evaluated first: a mandate never raises one
	if err != nil {
		return Estimate{}, err
	}
	if cover != nil && cover.Covered {
		need = mandateNeed(in.MandateID)
	}
	need = pod.approval(need) // a pod canary always waits for the Owner (C398.1)

	var token string
	if !preview {
		if token, err = s.o.Spend.NewToken(); err != nil {
			return Estimate{}, err
		}
	}
	est := Estimate{
		ID: s.o.NewID(), Token: token, ExpiresAt: now.Add(TokenTTL), Engine: name, Backend: st.Backend, Takes: len(pl.takes),
		Cost: CostBlock{Expected: bq.ExpectedMicro, Max: bq.MaxMicro, RetryAllowance: bq.RetryAllowanceMicro, Ceiling: bq.CeilingMicro, AttemptOverhead: bq.AttemptOverheadMicro},
		ETAS: bq.ETAS, PricePerHour: qp.PricePPH, GPUPools: append([]string{}, pq.Pools...),
		RequiresApproval: need.Needed, ApprovalReasons: need.Reasons, Budget: fit, BatchCap: caps.BatchMicro, Provider: st,
		Month: pot(caps.MonthlyMicro, u.MonthSettled+u.Outstanding), Day: pot(daily, u.PrincipalDaySettled+u.PrincipalOutstanding),
		Mandate: cover, Pod: pod.block(),
	}
	if !pq.ObservedAt.IsZero() && pq.Backend != provider.BackendFake {
		t := pq.ObservedAt
		est.PriceObservedAt = &t
	}
	for _, t := range pl.takes {
		for _, w := range t.Warnings {
			est.Warnings = append(est.Warnings, Warning{TakeIndex: t.TakeIndex, Code: w.Code, Field: w.Field, Severity: w.Severity, Text: w.Message})
		}
	}
	for i, it := range in.Items {
		pi := PlannedItem{Index: i, Mode: it.Mode}
		for _, k := range pl.items[i] {
			t := pl.takes[k]
			tp := TakePlan{TakeIndex: t.TakeIndex, RequestID: t.RequestID, Seed: t.Seed, Title: t.Title, Operator: t.Operator,
				ParentTrackID: t.ParentTrackID, DraftID: t.DraftID, ExpectedAudioS: t.ExpectedAudioS, MinAudioS: t.MinAudioS, TimeoutS: t.TimeoutS, Max: money.MicroUSD(t.MaxMicroUSD)}
			tp.TierB = ears.secs(k) > 0
			if e := pl.e2[k]; e != nil {
				tp.Engine, tp.Task, tp.TaskClass, tp.Edit, tp.Reference, tp.CrossEngine = name, e.Task, e.Class, e.Edit, e.Ref, e.Cross
			}
			pi.Takes = append(pi.Takes, tp)
		}
		est.Items = append(est.Items, pi)
	}
	if preview {
		return est, nil
	}
	if err := s.storeEstimate(ctx, p, est, pl.takes, qp, pq, bq, in.MandateID, pod.docOrNil()); err != nil {
		return Estimate{}, err
	}
	return est, nil
}

func pot(limit, used money.MicroUSD) Pot {
	return Pot{Cap: limit, Used: used, Left: max(limit-used, 0)}
}

// budgetFit says which caps a create would hit now, each checked on its own.
func budgetFit(u spend.Usage, c spend.Caps, daily, ceiling, reserve money.MicroUSD) CapFit {
	f := CapFit{Fits: true, WouldExceed: []string{}}
	if ceiling > c.BatchMicro {
		f.WouldExceed = append(f.WouldExceed, spend.CapBatch)
	}
	if u.MonthSettled+u.Outstanding+reserve > c.MonthlyMicro {
		f.WouldExceed = append(f.WouldExceed, spend.CapMonthly)
	}
	if u.PrincipalDaySettled+u.PrincipalOutstanding+reserve > daily {
		f.WouldExceed = append(f.WouldExceed, spend.CapDaily)
	}
	f.Fits = len(f.WouldExceed) == 0
	return f
}

func (s *Service) storeEstimate(ctx context.Context, p auth.Principal, est Estimate, takes []*planTake, qp spend.QuoteParams, pq provider.Quote, bq spend.BatchQuote, mandateID string, pod *podDoc) error {
	items, err := json.Marshal(takes)
	if err != nil {
		return err
	}
	hashes := make([]string, len(takes))
	for i, t := range takes {
		hashes[i] = t.RecipeHash
	}
	rh, _ := json.Marshal(hashes)
	var observed *string
	if !pq.ObservedAt.IsZero() {
		v := store.FormatTime(pq.ObservedAt)
		observed = &v
	}
	qd := quoteDoc{PricePPH: int64(qp.PricePPH), ListPricePPH: int64(pq.ListPricePPH), MarginPPM: s.o.PriceMarginPPM, RTFMilli: qp.RTFMilli,
		ColdStartS: qp.ColdStartS, IdleS: qp.IdleS, WorkersMax: qp.WorkersMax, MaxRuntimeS: qp.MaxRuntimeS, KillSlackS: qp.KillSlackS,
		AttemptOverheadS: bq.AttemptOverheadS, ETAS: bq.ETAS, GPUPools: append([]string{}, pq.Pools...), PriceObservedAt: observed, Pod: pod}
	qj, _ := json.Marshal(qd)
	reasons, _ := json.Marshal(est.ApprovalReasons)
	need := 0
	if est.RequiresApproval {
		need = 1
	}
	_, err = s.o.Store.W.ExecContext(ctx, `INSERT INTO estimates(id, principal_id, principal_kind, engine, backend, items_json, recipe_hashes, n_takes, quote_json,
		expected_micro_usd, max_micro_usd, retry_allowance_micro_usd, ceiling_micro_usd, price_pph_micro_usd, workers_max, idle_s,
		requires_approval, approval_reasons, token_hash, created_at, expires_at, mandate_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		est.ID, p.Key(), principalKind(p), est.Engine, est.Backend, string(items), string(rh), len(takes), string(qj),
		int64(bq.ExpectedMicro), int64(bq.MaxMicro), int64(bq.RetryAllowanceMicro), int64(bq.CeilingMicro), int64(qp.PricePPH), qp.WorkersMax, qp.IdleS,
		need, string(reasons), s.o.Spend.HashToken(est.Token), store.FormatTime(s.o.Now()), store.FormatTime(est.ExpiresAt), nullStr(mandateID))
	if err != nil {
		return fmt.Errorf("generation: store estimate: %w", err)
	}
	return nil
}

// cotIsFull reports whether a canonical request asks the model to plan the ABC score itself (cot=full), the
// phase that adds planning time to the quote.
func cotIsFull(requestJSON string) bool {
	var probe struct {
		Cot string `json:"cot"`
	}
	return json.Unmarshal([]byte(requestJSON), &probe) == nil && probe.Cot == "full"
}
