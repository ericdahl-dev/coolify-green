package poller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ericdahl-dev/coolify-green/internal/config"
	"github.com/ericdahl-dev/coolify-green/internal/coolify"
	"github.com/ericdahl-dev/coolify-green/internal/state"
)

// gatedFetcher holds Applications until released, so a test can act while a
// poll is in flight.
type gatedFetcher struct {
	*fakeFetcher
	entered chan struct{}
	release chan struct{}
}

func gate(f *fakeFetcher) *gatedFetcher {
	return &gatedFetcher{fakeFetcher: f, entered: make(chan struct{}, 8), release: make(chan struct{})}
}

func (g *gatedFetcher) Applications(ctx context.Context) ([]coolify.Resource, error) {
	g.entered <- struct{}{}
	<-g.release
	return g.fakeFetcher.Applications(ctx)
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func appsFake(n int) *fakeFetcher {
	f := newFake()
	f.topology = testTopology()
	for i := range n {
		f.apps = append(f.apps, coolify.Resource{
			Kind: coolify.KindApplication, UUID: fmt.Sprintf("a%d", i), Name: fmt.Sprintf("app-%d", i),
			Status: "running:healthy", EnvironmentID: 1,
		})
	}
	return f
}

// Run with -race: a refresh, a topology rebuild and a log read may all land
// while a poll is running.
func TestOverlappingPollsShareTheCacheSafely(t *testing.T) {
	p := newPoller(t, testConfig(t, ""), appsFake(20))
	ch := make(chan state.Snapshot, 16)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.InvalidateTopology()
			p.Poll(context.Background(), ch)
			_, _ = p.FetchDeploymentLogs(context.Background(), "studio", "d1")
		}()
	}
	wg.Wait()
}

func TestRefreshDuringAPollStillRebuildsTopology(t *testing.T) {
	g := gate(appsFake(1))
	p := New(testConfig(t, ""), func(config.Instance) (Fetcher, error) { return g, nil })
	ch := make(chan state.Snapshot, 4)

	p.ForceRefresh(context.Background(), ch)
	receive(t, g.entered) // topology already read by this poll
	p.InvalidateTopology()
	p.ForceRefresh(context.Background(), ch)
	close(g.release)
	receive(t, ch)
	receive(t, ch)

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.topologyCalls != 2 {
		t.Errorf("topology read %d times, want 2", g.topologyCalls)
	}
}

// A poll that started before the edit must not hand its old client, and so
// its old token, to the polls that follow.
func TestReloadDuringAPollUsesTheNewClient(t *testing.T) {
	two := "[[instances]]\nname = \"one\"\nurl = \"https://one.test\"\ntoken = \"%[1]s\"\n" +
		"[[instances]]\nname = \"two\"\nurl = \"https://two.test\"\ntoken = \"%[1]s\"\n"
	oldCfg, newCfg := testConfig(t, fmt.Sprintf(two, "old")), testConfig(t, fmt.Sprintf(two, "new"))
	older, newer := gate(appsFake(1)), appsFake(2)

	p := New(oldCfg, func(inst config.Instance) (Fetcher, error) {
		if inst.Token == "old" {
			return older, nil
		}
		return newer, nil
	})
	ch := make(chan state.Snapshot, 4)

	p.ForceRefresh(context.Background(), ch)
	receive(t, older.entered) // on instance "one"; "two" is still to come
	p.ReloadConfig(context.Background(), newCfg, ch)
	close(older.release)
	receive(t, ch)
	receive(t, ch)

	p.mu.Lock()
	defer p.mu.Unlock()
	for name, c := range p.caches {
		if c.client != Fetcher(newer) {
			t.Errorf("instance %q kept the client from the old config", name)
		}
	}
	for _, ps := range p.current {
		if len(ps.Resources) != 2 {
			t.Errorf("%s/%s shows %d resources from the old config, want 2", ps.Instance, ps.Name, len(ps.Resources))
		}
	}
}
