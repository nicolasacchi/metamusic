package mcpgen_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nicolasacchi/metamusic/internal/api"
	"github.com/nicolasacchi/metamusic/internal/auth"
	"github.com/nicolasacchi/metamusic/internal/ears/tierb/tierbtest"
	lt "github.com/nicolasacchi/metamusic/internal/library/librarytest"
	"github.com/nicolasacchi/metamusic/internal/servertest"
)

// TestNullFields_ConformToSchemas: a field the server answers as null is declared nullable, in the operation's OpenAPI response
// schema and in the output schemas MCP clients validate against (tools/list for a first-class tool, describe_operation for every
// one). Each step names the nulls its real answers must hold, so a fixture that stops producing one fails here.
func TestNullFields_ConformToSchemas(t *testing.T) {
	t.Parallel()
	scopes := []auth.Scope{auth.ScopeRead, auth.ScopeWrite, auth.ScopeGenerate}
	r := servertest.New(t, parityRigOptions())
	settle(r)
	deskSeed(r)
	seedEarsDoc(t, r, lt.TrackLuna, tierbtest.FromLyrics("[Verse 1]\nla la luna\n[Chorus]\nsing it loud\n[Outro]\nfade away", tierbtest.Opts{}))
	agent, _ := r.Agent(t, scopes...)
	human := r.Human(t)
	sess := r.MCP(t, scopes...)

	ops := map[string]api.OpInfo{}
	for _, op := range api.Operations(r.API) {
		ops[op.ID] = op
	}
	comps := inDefs(t, r.API.OpenAPI().Components.Schemas.Map())
	tools, err := sess.ListTools(callCtx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advertised := map[string]any{}
	for _, tl := range tools.Tools {
		advertised[tl.Name] = tl.OutputSchema
	}

	songs := map[string]any{"limit": 100}
	steps := []struct {
		op    string
		args  []map[string]any // one call each
		nulls []string
	}{
		{"get_song", eachID(t, r, `SELECT id FROM songs ORDER BY id`),
			[]string{"pick", "muse", "draft", "lineage", "song.angle_source", "sounds.tempo", "pick.pinned_by", "takes.[].ladder", "takes.[].tempo"}},
		{"list_songs", once(songs), []string{"items.[].pick"}},
		{"search_sounds", once(songs), []string{"songs.[].pick"}},
		{"get_muse", eachID(t, r, `SELECT id FROM muses ORDER BY id`), []string{"songs.[].pick"}},
		{"get_muse_board", once(songs), []string{"rows.[].muse"}},
		{"pin_pick", []map[string]any{{"id": oneID(r, `SELECT song_id FROM song_picks WHERE take_id IS NOT NULL ORDER BY song_id LIMIT 1`), "take_id": nil}},
			[]string{"proposal", "pick.pinned_by"}},
		{"get_curation_settings", once(nil), []string{"updated_by"}},
		{"check_abc", once(map[string]any{"abc": "X:1\nK:C\nCD&EF|\n"}), []string{"header"}},
		{"create_plan_from_take", once(map[string]any{"id": lt.TrackLuna}), []string{"edit", "verdict", "critic_verdict", "verdicts.owner", "verdicts.critic"}},
		{"get_critic_bench", once(nil), []string{"critics.[].slot_bias", "critics.[].scores.lines", "critics.[].scores.ratings"}},
		{"propose_patch", once(m5SongPRCases[0].Args(r, nil)), []string{"diff.style"}},
		{"get_track_tier_b", once(map[string]any{"id": lt.TrackLuna}), []string{"adherence", "models.pitch"}},
		{"get_track_diction", once(map[string]any{"id": lt.TrackLuna}), []string{"lexicon_hits", "lines.[].mark.human", "lines.[].mark.critic"}},
		{"get_transform_capabilities", once(nil), nil},
		{"list_engines", once(nil), []string{"engines.[].unavailable_reason", "engines.[].adoption.via"}},
		{"estimate_generation", once(map[string]any{"items": []map[string]any{{"mode": "new_seed", "parent_track_id": lt.TrackLuna}}}), []string{"items.[].takes.[].task_class"}},
		{"create_record", []map[string]any{{"title": "Synthetic Record 001", "song_ids": l2Songs(r, 2)}}, []string{"slots.[].side"}},
	}
	for _, s := range steps {
		op, ok := ops[s.op]
		if !ok {
			t.Fatalf("%s is not registered", s.op)
		}
		schemas := map[string]*jsonschema.Resolved{"the OpenAPI response schema": resolve(t, s.op, map[string]any{
			"allOf": []any{inDefs(t, restSchema(t, r, op))}, "$defs": comps})}
		client := human // a human judgment has no MCP face
		if op.Meta.MCP == "tool" || op.Meta.MCP == "generic" {
			client = agent
			res, err := sess.CallTool(callCtx(), &mcp.CallToolParams{Name: "describe_operation", Arguments: map[string]any{"operation_id": s.op}})
			if err != nil || res.IsError {
				t.Fatalf("describe_operation %s: %v %+v", s.op, err, res)
			}
			schemas["the described MCP output schema"] = resolve(t, s.op, res.StructuredContent.(map[string]any)["output_schema"])
		}
		if op.Meta.MCP == "tool" {
			schemas["the tools/list output schema"] = resolve(t, s.op, advertised[s.op])
		}
		nulls := map[string]bool{}
		for i, args := range s.args {
			path, body, headers := restRequest(t, r.API, op, args)
			if op.Meta.Idempotency == "create" {
				headers = append(headers, "Idempotency-Key", "nulls-"+s.op)
			}
			resp := client.Do(t, op.Method, path, body, headers...)
			if resp.Status/100 != 2 {
				t.Fatalf("%s: %d %s", s.op, resp.Status, resp.Body)
			}
			v := resp.JSON(t)
			nullPaths(v, "", nulls)
			for name, rs := range schemas {
				if err := rs.Validate(v); err != nil {
					t.Errorf("%s (call %d): the answer violates %s: %v", s.op, i, name, err)
					delete(schemas, name) // one failure per schema is enough
				}
			}
		}
		for _, p := range s.nulls {
			if !nulls[p] {
				t.Errorf("%s: no answer holds a null %s: the step checks nothing for it", s.op, p)
			}
		}
	}
}

func once(args map[string]any) []map[string]any { return []map[string]any{args} }

// eachID returns one {id} argument object per row of q.
func eachID(t *testing.T, r *servertest.Rig, q string) []map[string]any {
	t.Helper()
	rows, err := r.Store.R.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, map[string]any{"id": id})
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		t.Fatalf("%s: %d rows, %v", q, len(out), err)
	}
	return out
}

// restSchema is the schema of op's 2xx JSON response in the OpenAPI document.
func restSchema(t *testing.T, r *servertest.Rig, op api.OpInfo) any {
	t.Helper()
	for code, resp := range pathOperation(r.API, op).Responses {
		if mt := resp.Content["application/json"]; code[0] == '2' && mt != nil {
			return mt.Schema
		}
	}
	t.Fatalf("%s has no 2xx JSON response", op.ID)
	return nil
}

// inDefs renders v as JSON with its component references pointing into $defs, so a plain JSON Schema validator resolves them.
func inDefs(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(bytes.ReplaceAll(b, []byte("#/components/schemas/"), []byte("#/$defs/")), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// nullPaths collects the dotted path of every null in v; an array element is [].
func nullPaths(v any, path string, out map[string]bool) {
	at := func(k string) string {
		if path == "" {
			return k
		}
		return path + "." + k
	}
	switch x := v.(type) {
	case nil:
		out[path] = true
	case map[string]any:
		for k, e := range x {
			nullPaths(e, at(k), out)
		}
	case []any:
		for _, e := range x {
			nullPaths(e, at("[]"), out)
		}
	}
}
