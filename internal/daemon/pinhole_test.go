package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/danielbodart/gokit/await"
	"github.com/danielbodart/portical/internal/fakes"
	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/pinhole"
	"github.com/danielbodart/portical/internal/source"
)

// keeper stands in for the pinholes, which have tests of their own.
type keeper struct {
	tally   pinhole.Tally
	block   bool
	started chan struct{}
	// What the router had been asked by the time each call came.
	passes, cleanups [][]string
	router           *fakes.Gateway
}

func (k *keeper) Pass(ctx context.Context, _ source.Desired) pinhole.Tally {
	k.passes = append(k.passes, k.router.Actions())
	if k.block {
		close(k.started)
		<-ctx.Done()
	}
	return k.tally
}

func (k *keeper) Cleanup(context.Context) { k.cleanups = append(k.cleanups, k.router.Actions()) }

func withPinholes(t *testing.T, quirks fakes.Quirks, tally pinhole.Tally) (*harness, *keeper) {
	h := newHarness(t, quirks)
	k := &keeper{tally: tally, router: h.router, started: make(chan struct{})}
	h.daemon.pinholes = k
	return h, k
}

func TestPinholesComeAfterEveryForwardIsInPlace(t *testing.T) {
	h, k := withPinholes(t, fakes.Quirks{}, pinhole.Tally{})
	h.running(nginx())
	h.once(t)
	if len(k.passes) != 1 || !slices.Contains(k.passes[0], "AddPortMapping") {
		t.Errorf("got %v", k.passes)
	}
}

func TestPinholesAreStillKeptWhenTheMappingsCannotBeRead(t *testing.T) {
	h, k := withPinholes(t, fakes.Quirks{EndOfTableCode: 606}, pinhole.Tally{})
	if _, err := h.daemon.Once(ctx); err == nil {
		t.Error("want the pass to fail")
	}
	if len(k.passes) != 1 {
		t.Errorf("got %v", k.passes)
	}
}

// Nothing is known to be wanted, which must not read as nothing being wanted.
func TestPinholesAreLeftAloneWhenTheSourceFails(t *testing.T) {
	h, k := withPinholes(t, fakes.Quirks{}, pinhole.Tally{})
	h.source.FailWith(errors.New("docker is down"))
	if _, err := h.daemon.Once(ctx); err == nil || len(k.passes) != 0 {
		t.Errorf("got %v after %v", err, k.passes)
	}
}

func TestStoppingDoesNotWaitForPinholes(t *testing.T) {
	h, k := withPinholes(t, fakes.Quirks{}, pinhole.Tally{})
	k.block = true
	h.running(nginx())
	cancel, done := h.launch()
	<-k.started
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
	if !slices.Equal(h.ports(), []int{9999}) {
		t.Errorf("got %v", h.ports())
	}
}

func TestCleanupClosesPinholesLastAndWhateverHappened(t *testing.T) {
	h, k := withPinholes(t, fakes.Quirks{}, pinhole.Tally{})
	h.running(nginx())
	h.once(t)
	if err := h.daemon.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if len(k.cleanups) != 1 || !slices.Contains(k.cleanups[0], "DeletePortMapping") {
		t.Errorf("got %v", k.cleanups)
	}

	h, k = withPinholes(t, fakes.Quirks{EndOfTableCode: 606}, pinhole.Tally{})
	if err := h.daemon.Cleanup(ctx); err == nil || len(k.cleanups) != 1 {
		t.Errorf("got %v after %v", err, k.cleanups)
	}
}

func TestStatusCountsPinholesOnlyWhereThereAreSome(t *testing.T) {
	for want, tally := range map[string]tally{
		"3 forwards": {forwarded: 3},
		"3 forwards, 2 pinholes, 1 in conflict, 3 failed": {forwarded: 3, conflicts: 1, failed: 1, pinholes: pinhole.Tally{Open: 2, Failed: 2}},
		"0 forwards, 1 pinhole":                           {pinholes: pinhole.Tally{Open: 1}},
		"0 forwards, 0 pinholes, 1 failed":                {pinholes: pinhole.Tally{Failed: 1}},
	} {
		if got := status(tally, nil); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestThePinholeSummaryIsSaidWhenItChanges(t *testing.T) {
	h, k := withPinholes(t, fakes.Quirks{}, pinhole.Tally{Open: 2, Failed: 1})
	h.source.Want(source.Desired{Pinholes: []model.DesiredPinhole{{Port: 8080, Protocol: model.TCP, Owner: "web"}}})
	h.once(t)
	h.once(t)
	k.tally = pinhole.Tally{Open: 3}
	h.once(t)
	if got := h.log.Lines(); !slices.Equal(got, []string{"2 pinholes open, 1 failed", "3 pinholes open"}) {
		t.Errorf("got %q", got)
	}
}

func TestRunTellsSystemdAboutPinholes(t *testing.T) {
	h, _ := withPinholes(t, fakes.Quirks{}, pinhole.Tally{Open: 1})
	h.run(t)
	await.Until(t, "the status to count the pinhole", func() bool { return slices.Contains(h.notified(), "STATUS=0 forwards, 1 pinhole") })
}
