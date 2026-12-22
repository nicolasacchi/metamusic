package mcpgen_test

import (
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nicolasacchi/metamusic/internal/auth"
	"github.com/nicolasacchi/metamusic/internal/engine/yue2"
	"github.com/nicolasacchi/metamusic/internal/export"
	"github.com/nicolasacchi/metamusic/internal/exports"
	"github.com/nicolasacchi/metamusic/internal/judgments"
	"github.com/nicolasacchi/metamusic/internal/library"
	"github.com/nicolasacchi/metamusic/internal/playlists"
	"github.com/nicolasacchi/metamusic/internal/trackctx"
)

// toolsCeilingBytes is the absolute C41 ceiling: the compact-JSON tools array
// of tools/list (about 10 000 tokens at 4 bytes per token).
//
// M2b-B2 (D-M2b-22) re-baselined 40000 -> 55500 (measured 55308, about 13 800 tokens): the four tools agents
// call every session (next_duel, submit_duel, get_track_analysis, get_track_spectrogram) are first-class, and
// create_duel, get_ladder and compare_tracks were demoted to mcp generic (call_operation) because the seven
// M2b tools alone were 28 198 bytes, over the 16 000 byte rule.
//
// M2c-B1 re-baselined 55500 -> 56200 (measured 56122, +814): the nullable flac link and lossy flag of
// get_media_links, recipe_known/lossy on the first-class track shapes and two search_tracks parameters.
//
// M3-B2 (D-M3-36) re-baselined 56200 -> 87300 (measured 87295, +31 173, 32 tools): seven first-class M3 tools whose
// output schemas (Estimate, Batch, Job) are ~3 KB each plus the generation/env fields of the track shapes. D-M3-36
// demoted get_budget, list_jobs, get_batch and request_approval to generic and shortened every M3 description to
// 200 characters; the seven M3 tools alone are still ~29 000 bytes, over the 16 000 byte rule, and the remaining
// steps (demoting M2 tools) were NOT taken: the plan says to stop and ask the operator (see the M3-B2 report).
//
// L1-B2 (D-L1-20) re-baselined 87300 -> 102600 (measured 102587, +15 287, 39 tools): the seven first-class L1 tools at that point (six after the list_songs demotion below)
// (list_muses, get_muse, create_muse, list_songs, get_song, propose_pick, search_sounds) take 15 285 compact bytes, inside
// the 16 000 byte rule (TestToolsList_L1Budget), so no demotion was needed; the nine other L1 operations and the two
// human-judgment ones add nothing to tools/list.
//
// L1-B5 bound the list_songs and search_sounds filters (C96, +~810 bytes each) and the C98 track fields; the seven tools
// then measured 16 905, so list_songs was demoted to generic (D-L1-20): the six remaining L1 tools take ~14 700. The ceiling is re-baselined 102600 -> 103500 (measured 103405) for the
// C98 fields (song_id, is_pick, session_id, TrackDetail.song, the /context sections and library_model).
//
// Merging main (songwriting targets) re-baselined 103500 -> 104300 (measured 104266, +861): get_songwriting_settings and the
// lint Issue's optional details object.
//
// M4a-X1 merge: 104300 -> 104500 (measured 104472, +206): the nullable cover object of get_media_links.
//
// Wave 4b: 104500 -> 104700 (measured 104656, +156): song_title and song_angle on the TrackSummary rows.
//
// Wave 4a (D1) on top of 4b: 104700 -> 104800 (measured 104699, +43): the nullable step_up_until of whoami.
//
// L2-F2 (D-L2-21) re-baselined 104800 -> 107100 (measured 106964, +2 265, 39 tools): L2 adds no dedicated tool. The five planned
// tools measured 15 645 bytes, over the 9 000 byte rule; after the rule's demotions get_record and propose_record still took
// 10 940, and the operator decided on 2026-10-28 to make them generic too (15 generic, 2 human-only). The +2 265 bytes are
// the curation filters of search_sounds and search_tracks and the L2 fields of get_song, get_muse, get_stats and the
// context bundle.
//
// L3-F2 (operator decision of 2026-11-01: L3 adds no dedicated tool, the plan's list_next_actions and propose_taxonomy are generic)
// re-baselined 107100 -> 108300 (measured 108228 on top of the degraded-startup change, +1 264, 39 tools: +60 are that change's). The seven L3 operations add nothing to tools/list; the bytes
// are the schemas the freeze adds to two existing first-class tools: get_song.features (+820, tempo, energy and key with their
// bases, the subject and the pending flag; enums left out) and the key and energy blocks of get_track_analysis (+384).
//
// M5-F2 (operator decision of 2026-11-03: M5 adds no dedicated tool; all nine operations are generic or excluded; TestToolsList_M5Budget)
// re-baselined 108300 -> 109750 (measured 109650, +1 422 over L3's 108 228, still 39 tools). The nine operations add nothing to
// tools/list; the bytes are schema growth on six existing tools: Comment.voice and origin_callback_id on add_comment and
// update_comment (+298 each), Duel.section and the per-slot windows on next_duel and submit_duel (+374 each), and the song_pr
// mode and patch_id on estimate_generation and estimate_variant (+39 each). Docs and enums of the new fields were left out.
// T1-F1b: re-baselined 109750 -> 110556 (measured 110456, +806): search_tracks (a first-class tool) gains the origin and lyrics_of parameters and TrackSummary gains transform.
//
// E2-F2 re-baselined 110556 -> 115327 (measured 115227, +4 771; no new tool, list_engines is generic, D-E2-35): schema growth
// on twelve existing tools, all additive. estimate_generation +1 484 input (item engine, edit, reference, the ACE patch fields,
// options, six modes) and +641 output (per-take engine, task, class, edit, reference, cross_engine), estimate_variant +1 091
// (the same Patch and Estimate), get_track +1 269 (recipe.acestep, stems, lrc), get_media_links +300 (stem and lrc links),
// search_tracks +162 (engine filter), the job tools +66 each (task, stem), get_system_info +53 (engines). Docs and numeric
// constraints of the new fields were left out of the tool schemas; describe_operation and the server validate them.
//
// E2-J3 re-baselined 115327 -> 115405 (measured 115305, +78 over 115227): JobTimings.extra, an optional number map on the job tools.
//
// ace-cover + ace-stem-remix merge: re-baselined 115622 (main, source_stem +217) -> 115968 (measured 115868, +100 headroom). Cover
// (+78 on its own branch: EditIn.strength, TakeEdit.strength, EngineCaps.cover, the cover mode) and edit.source_stem (remix) both ship.
//
// U1-R1 (C306.4): TrackRating gains mine, others and average (the Owner's wire value, human, is unchanged), re-baselined
// 115968 -> 117300 (measured 117206, +1338 over 115868, +94 headroom): the per-user rating shape on get_track, rate_track and
// update_track.
//
// U1-F2 merged after U1-R1: whoami's output schema gains role, user and allowed_ops (C304.3). Re-baselined 117300 -> 117406
// (measured 117306 with both lanes, +100 headroom).
//
// G1-F2 (C323, Revision 2): the job views (get_job, list_jobs, the get_batch job rows) expose kind, enum generate|analyze|plan.
// Re-baselined 117406 -> 117772 (measured 117672, +266 over 117406, +100 headroom); the program's 4 000-byte growth budget
// (Revision 2) is 266 spent by this lane.
//
// EARS-S1 (M5b C338.1, D-EARS-17): the dossier's tier enum gains B (get_track_analysis output schema). Re-baselined 117772 -> 117776
// (measured 117676, +4 over 117672, +100 headroom); the Ears track's 1 200-byte share of the program budget has 4 bytes spent.
// get_track_tier_b is generic and adds nothing to tools/list.
//
// EARS-G1 (M5b C339.3/.4, lane ears-quote): estimate_generation gains options.tier_b, the take plans gain tier_b and the warning code
// list names the four tier_b_* codes (estimate_generation and estimate_variant). Re-baselined 117776 -> 117931 (measured 117831,
// +155 over 117676, +100 headroom); the Ears track's 1 200-byte share has 159 bytes spent (4 + 155).
//
// EARS-G2 (M5b C340.1, lane ears-analyze): estimate_generation's item gains the mode analyze and track_ids, and the warning code list
// names no_lyrics and lossy_master. Re-baselined 117931 -> 118071 (measured 117971, +140 over 117831, +100 headroom); the Ears track's
// 1 200-byte share has 299 bytes spent (4 + 155 + 140).
//
// DESK-M1 (M5b C360.2, lane desk-gen): estimate_generation's item gains the mode render_plan and the nested desk object (DeskItemIn:
// plan_ids, and the plan_seeds fields n_seeds, seeds and cot that DESK-M2 reads). Re-baselined 118071 -> 118756 (measured 118656,
// +685 over 117971, +100 headroom); the Desk track's 1 000-byte share of the program budget has 685 bytes spent.
//
// BULK-P6 (C398.2): estimate_generation gains options.pod_canary (an enum of one value, a three-word doc). Re-baselined 118756 -> 119142
// (measured 119042, +286 over the 118756 the tree measured before this lane, +100 headroom; the plan's budget is 300 bytes). The estimate
// output's pod block and list_pods (generic) add nothing to tools/list.
//
// Nullable response fields: not re-baselined (measured 118994). Declaring them measured 119194, over the ceiling; slimOutputSchema dropping
// the type beside an enum that lists null keeps it under. The next growth means demoting first-class tools to generic (C41).
const toolsCeilingBytes = 119142

// TestToolsList_Ceiling: tools/list stays within the absolute ceiling. The
// measured size at the M2a-B4a contract freeze is recorded in its commit message.
func TestToolsList_Ceiling(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sess := r.client(t, r.token(t, "ceiling", auth.ScopeRead))
	res, err := sess.ListTools(callCtx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(res.Tools)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("tools/list: %d tools, %d compact bytes (ceiling %d)", len(res.Tools), len(b), toolsCeilingBytes)
	if len(b) > toolsCeilingBytes {
		t.Fatalf("tools/list is %d compact bytes, over the %d ceiling: demote first-class tools to generic (C41)", len(b), toolsCeilingBytes)
	}
}

// TestToolsList_SlimOutputSchemas: advertised output schemas carry the result
// shape only; descriptions stay available through describe_operation.
func TestToolsList_SlimOutputSchemas(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sess := r.client(t, r.token(t, "slim", auth.ScopeRead))
	res, err := sess.ListTools(callCtx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		if tl.OutputSchema == nil {
			continue
		}
		b, _ := json.Marshal(tl.OutputSchema)
		var doc map[string]any
		_ = json.Unmarshal(b, &doc)
		var walk func(path string, v any)
		walk = func(path string, v any) {
			m, ok := v.(map[string]any)
			if !ok {
				return
			}
			for k, x := range m {
				switch k {
				case "description", "additionalProperties", "required":
					if path != "properties" { // a property may be called "description"
						t.Errorf("%s: output schema keeps %q at %s", tl.Name, k, path)
					}
				}
				walk(k, x)
			}
		}
		walk("", doc)
	}
	// the full documentation is one call away
	desc, err := sess.CallTool(callCtx(), &mcp.CallToolParams{Name: "describe_operation", Arguments: map[string]any{"operation_id": "get_track"}})
	if err != nil || desc.IsError {
		t.Fatalf("describe_operation: %v %+v", err, desc)
	}
	b, _ := json.Marshal(desc.StructuredContent)
	var doc struct {
		OutputSchema map[string]any `json:"output_schema"`
	}
	_ = json.Unmarshal(b, &doc)
	if doc.OutputSchema == nil {
		t.Errorf("describe_operation lost the full output schema: %s", b)
	}
}

// TestOutputSchemas_M2aShapes validates filled-in values of the new output
// types against the schemas tools/list advertises: nullable fields are declared
// nullable, and keys such as _budget and _links pass.
func TestOutputSchemas_M2aShapes(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sess := r.client(t, r.token(t, "shapes", auth.ScopeRead))
	lres, err := sess.ListTools(callCtx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	schemas := map[string]*jsonschema.Resolved{}
	for _, tl := range lres.Tools {
		if tl.OutputSchema == nil {
			continue
		}
		b, _ := json.Marshal(tl.OutputSchema)
		var s jsonschema.Schema
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatalf("%s: %v", tl.Name, err)
		}
		rs, err := s.Resolve(nil)
		if err != nil {
			t.Fatalf("%s: %v", tl.Name, err)
		}
		schemas[tl.Name] = rs
	}
	stars := 4
	ref := auth.PrincipalRef{Kind: "human", ID: "human", Name: "human"}
	row := &library.RatingRow{Stars: &stars, Verdict: nil, By: ref, UpdatedAt: "2026-10-06T12:00:00Z"}
	lint := yue2.LintResult{Errors: []yue2.Issue{}, Warnings: []yue2.Issue{{Code: "no_sections", Severity: "warning", Message: "m"}}, EstimatedDurationS: 105.6, DurationBasis: "lyrics_default_bpm"}
	draft := library.DraftDetail{Sections: []library.DraftSection{}, Collections: []string{}, Group: []library.GroupMember{}, Lint: lint, Revision: 2, Editable: true}
	draft.Request.ABC = new(string)
	tc := judgments.Comment{ID: "c1", TrackID: "t1", Body: "b", Link: "/tracks/t1?t=1.0", URL: "http://x/tracks/t1?t=1.0", Kind: "fix", State: "open", Source: "mcp", Author: ref}
	tests := []struct {
		tool  string
		value any
	}{
		{"rate_track", library.TrackRating{TrackID: "t1", Human: row, Critic: nil}},
		{"rate_track", library.TrackRating{TrackID: "t1", Human: nil, Critic: row}},
		{"set_tags", library.TrackTags{TrackID: "t1", Tags: []library.TagRef{{Name: "ballad", Sources: []string{"human", "inherited"}}}}},
		{"add_comment", tc},
		{"update_comment", func() judgments.Comment {
			c := tc
			at := 12.3
			c.AtSecond, c.Section = &at, &judgments.SectionRef{Label: "chorus 1", Source: "plan", Confidence: 0.7}
			return c
		}()},
		{"create_draft", draft},
		{"lint_recipe", yue2.LintReport{OK: true, Items: []yue2.LintResult{lint}, BatchErrors: []yue2.Issue{}}},
		{"list_playlists", map[string]any{"items": []playlists.PlaylistSummary{{ID: "p1", Name: "n", ItemsCount: 1, Revision: 1}}}},
		{"create_playlist", playlists.Playlist{ID: "p1", Items: []playlists.Item{{Position: 1, Track: library.TrackSummary{StyleTerms: []string{}, Tags: []string{}}}}}},
		{"export_jsonl", exports.Export{ID: "e1", Kind: "songs_jsonl", JSONL: &exports.JSONLInfo{Renamed: []exports.Rename{}, Validation: exports.Validation{OK: true, Issues: []exports.ExportIssue{}}, ABCFiles: []exports.ABCFile{}, Warnings: []export.Note{}, Style: exports.StyleInfo{KeyOrder: []string{}}}}},
		{"get_track_context", trackctx.Bundle{Format: "mm.context/1", Track: map[string]any{"id": "t1", "stars": nil},
			Recipe: map[string]any{}, Provenance: map[string]any{}, Lineage: map[string]any{}, Judgments: map[string]any{}, Perception: map[string]any{}, Listening: map[string]any{}, NextActions: []string{"x"},
			Links: map[string]any{"stream": map[string]any{"mp3": "u"}}, Budget: trackctx.Budget{Chars: 100, Limit: 24000, Truncated: []string{}}}},
	}
	for _, c := range tests {
		rs, ok := schemas[c.tool]
		if !ok {
			t.Errorf("%s: no advertised outputSchema", c.tool)
			continue
		}
		b, err := json.Marshal(c.value)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		_ = json.Unmarshal(b, &v)
		if err := rs.Validate(v); err != nil {
			t.Errorf("%s: %s violates its outputSchema: %v", c.tool, b, err)
		}
	}
}
