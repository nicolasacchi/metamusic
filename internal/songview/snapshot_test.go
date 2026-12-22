package songview_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/nicolasacchi/metamusic/internal/library/librarytest"
	"github.com/nicolasacchi/metamusic/internal/provenance"
	"github.com/nicolasacchi/metamusic/internal/songs/songstest"
	"github.com/nicolasacchi/metamusic/internal/songview"
)

// The Reconciler maps a new take to its Song in one transaction (phase A), then writes the Pick and clears the queue in a
// second (phase B). A read that overlaps it must answer the state before or the state after: a missing Pick, or a missing
// Song, beside "nothing pending" tells the caller to stop asking for something that exists. These tests settle just
// before the n-th SQL statement of the read, for every n.

// hookConn is a reader connection that calls before ahead of every query.
type hookConn struct {
	driver.Conn
	before func()
}

func (c hookConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.before()
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c hookConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}

type hookConnector struct {
	drv    driver.Driver
	dsn    string
	before func()
}

func (c hookConnector) Driver() driver.Driver { return c.drv }

func (c hookConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return hookConn{conn, c.before}, nil
}

// overlapWorld is a World whose Reconciler also writes Picks.
type overlapWorld struct {
	*songstest.World
	prov  *provenance.Service
	fault error // returned between the two phases
}

func newOverlapWorld(t *testing.T) *overlapWorld {
	t.Helper()
	w := &overlapWorld{World: songstest.New(t)}
	w.prov = provenance.New(provenance.Options{Store: w.St, Muses: w.Muses, Songs: w.Songs, Sessions: w.Sessions, Picks: w.Picks,
		Now: func() time.Time { return w.Now }, NewID: w.NewID, FaultAfterPhaseA: func() error { return w.fault }})
	return w
}

func (w *overlapWorld) settle() {
	w.T.Helper()
	if _, err := w.prov.Settle(context.Background()); err != nil {
		w.T.Fatalf("settle: %v", err)
	}
}

// settlePhaseA leaves the queue as it is between the two transactions of a pass.
func (w *overlapWorld) settlePhaseA() {
	w.T.Helper()
	w.fault = errors.New("stopped between the phases")
	defer func() { w.fault = nil }()
	if _, err := w.prov.Settle(context.Background()); !errors.Is(err, w.fault) {
		w.T.Fatalf("settle: %v, want it stopped after phase A", err)
	}
}

// view is the service over a reader pool of its own that calls before ahead of every query.
func (w *overlapWorld) view(before func()) *songview.Service {
	st := *w.St
	st.R = sql.OpenDB(hookConnector{drv: w.St.R.Driver(), dsn: "file:" + (&url.URL{Path: w.Path}).EscapedPath() + "?_pragma=busy_timeout(5000)&_pragma=query_only(1)", before: before})
	w.T.Cleanup(func() { _ = st.R.Close() })
	return songview.New(&st, w.Muses, w.Songs, w.Sessions, w.Picks, nil, nil, nil, func() time.Time { return w.Now })
}

// settleAtEveryStatement runs read on a fresh world per statement of the read, with a settle committed right before it, and
// a last time undisturbed. setup returns the id to read and the take the settle makes the Pick.
func settleAtEveryStatement(t *testing.T, setup func(w *overlapWorld) (id, pick string), read func(n int, sv *songview.Service, id, pick string)) {
	t.Helper()
	for n := 1; ; n++ {
		w := newOverlapWorld(t)
		id, pick := setup(w)
		seen := 0
		read(n, w.view(func() {
			if seen++; seen == n {
				w.settle()
			}
		}), id, pick)
		if seen < n {
			if n == 1 {
				t.Fatal("the read ran no statement through the hooked pool")
			}
			t.Logf("settled before each of %d statements", n-1)
			return
		}
		if w.Count(`SELECT COUNT(*) FROM song_picks`) == 0 {
			t.Fatal("the settle wrote no Pick")
		}
	}
}

func overlapTrack(w *overlapWorld) string {
	return w.Sc.Track(w.Sc.Recipe("syn_overlap_v1", "pop"), "Synthetic Overlap", "", w.Sc.At(0))
}

func TestSongView_GetOverlappingASettle(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, by string
		found    bool // the Song exists before the settle
		before   int  // its takes before the settle
		after    int  // and after it
		setup    func(w *overlapWorld) (id, pick string)
	}{
		{"a Song whose Pick is due", "song", true, 1, 1, func(w *overlapWorld) (string, string) {
			track := overlapTrack(w)
			w.settlePhaseA()
			return w.SongOfTrack(track), track
		}},
		{"a take without a Song", "track", false, 0, 1, func(w *overlapWorld) (string, string) {
			track := overlapTrack(w)
			return track, track
		}},
		{"a draft without a Song", "draft", false, 0, 1, func(w *overlapWorld) (string, string) {
			track := overlapTrack(w)
			return w.Sc.Draft("syn_overlap_v2", librarytest.DraftOpts{Fulfilled: track}), track
		}},
		{"a draft whose Song is about to retire", "draft", true, 0, 2, func(w *overlapWorld) (string, string) {
			root := overlapTrack(w)
			draft := w.Sc.Draft("syn_overlap_v3", librarytest.DraftOpts{})
			w.settle()
			child := w.Sc.Track(w.Sc.Recipe("syn_overlap_v4", "pop"), "Synthetic Child", root, w.Sc.At(2))
			w.Sc.Fulfil(draft, child)
			return draft, child // the newest take
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			settleAtEveryStatement(t, c.setup, func(n int, sv *songview.Service, id, pick string) {
				v, err := sv.Get(context.Background(), songstest.HumanP, id, songview.GetOptions{By: c.by, IncludeEvents: 10})
				if pe := problemOf(err); pe != nil && !c.found {
					if pe.Code != "NOT_FOUND" || pe.Details["pending"] != true {
						t.Errorf("statement %d: %v %v, want NOT_FOUND with details.pending", n, pe, pe.Details)
					}
					return
				}
				if err != nil {
					t.Fatalf("statement %d: %v", n, err)
				}
				if v.Song.Retired || (v.Pick == nil) != v.Pending || (v.Pick == nil) != (len(v.Events) == 0) {
					t.Errorf("statement %d: retired %v, takes %d, pick %+v, events %d, pending %v", n, v.Song.Retired, v.TakesTotal, v.Pick, len(v.Events), v.Pending)
				}
				takes := c.before
				if v.Pick != nil {
					takes = c.after
					if v.Pick.TakeID == nil || *v.Pick.TakeID != pick {
						t.Errorf("statement %d: the Pick is %+v, want take %s", n, v.Pick, pick)
					}
				}
				if v.TakesTotal != takes {
					t.Errorf("statement %d: %d takes, want %d (pending %v)", n, v.TakesTotal, takes, v.Pending)
				}
			})
		})
	}
}

func TestForTrack_OverlappingASettle(t *testing.T) {
	t.Parallel()
	settleAtEveryStatement(t, func(w *overlapWorld) (string, string) {
		track := overlapTrack(w)
		w.settlePhaseA()
		return track, track
	}, func(n int, sv *songview.Service, id, want string) {
		out, err := sv.ForTrack(context.Background(), id)
		if err != nil {
			t.Fatalf("statement %d: %v", n, err)
		}
		pick, _ := out.Song["pick"].(map[string]any)
		if out.Song == nil || out.Song["takes"] != 1 || (pick == nil) != (out.Song["pending"] == true) || (pick != nil && pick["take_id"] != want) {
			t.Errorf("statement %d: song section %+v", n, out.Song)
		}
	})
}
