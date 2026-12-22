package songview_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nicolasacchi/metamusic/internal/ladder"
	"github.com/nicolasacchi/metamusic/internal/provenance"
	"github.com/nicolasacchi/metamusic/internal/songs/songstest"
	"github.com/nicolasacchi/metamusic/internal/songview"
)

// ladderFunc is a ladder source that runs f while get_song is being assembled.
type ladderFunc func()

func (f ladderFunc) Strengths(context.Context, []string) (map[string]ladder.Strength, float64, error) {
	f()
	return nil, 1, nil
}

// The Reconciler maps a new take to its Song in one transaction and writes the Pick and clears the queue in a second. A
// get_song that overlaps the second one must be entirely before or entirely after it: "not pending" beside a missing
// Pick tells the reader to stop polling on a Song that has a Pick.
func TestSongView_PickAndPendingAreOneSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := songstest.New(t)
	clock := func() time.Time { return w.Now }
	stop := errors.New("stopped between the phases")
	fault := stop
	prov := provenance.New(provenance.Options{Store: w.St, Muses: w.Muses, Songs: w.Songs, Sessions: w.Sessions, Picks: w.Picks, Now: clock, NewID: w.NewID,
		FaultAfterPhaseA: func() error { return fault }})
	track := w.Sc.Track(w.Sc.Recipe("syn_snapshot_v1", "pop"), "Synthetic Snapshot", "", w.Sc.At(0))
	if _, err := prov.Settle(ctx); !errors.Is(err, stop) {
		t.Fatalf("settle: %v, want it stopped after the take got its Song", err)
	}
	fault = nil
	settled := false
	sv := songview.New(w.St, w.Muses, w.Songs, w.Sessions, w.Picks, nil, ladderFunc(func() {
		if settled {
			return
		}
		settled = true
		if _, err := prov.Settle(ctx); err != nil {
			t.Errorf("settle: %v", err)
		}
	}), nil, clock)

	get := func() songview.View {
		t.Helper()
		v, err := sv.Get(ctx, songstest.HumanP, track, songview.GetOptions{By: "track"})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := get()
	if !settled {
		t.Fatal("the Reconciler did not run during the read")
	}
	if v.TakesTotal != 1 || (v.Pick == nil) != v.Pending {
		t.Errorf("overlapping a settle: takes %d, pick %+v, pending %v; a rendered Song without a Pick must be pending", v.TakesTotal, v.Pick, v.Pending)
	}
	if v = get(); v.Pending || v.Pick == nil || v.Pick.TakeID == nil || *v.Pick.TakeID != track {
		t.Errorf("after the settle: pick %+v pending %v", v.Pick, v.Pending)
	}
}
