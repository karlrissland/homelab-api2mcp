package discovery

import (
	"context"
	"testing"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

func TestAdmissionsCancellationAndGenerationFence(t *testing.T) {
	index := NewAdmissions()
	app := manifest.App{Name: "demo", Registration: &manifest.RegistrationIdentity{Generation: "one"}}
	if _, _, err := index.Begin(context.Background(), app, false); err == nil {
		t.Fatal("unready generation admitted")
	}
	ctx, finish, err := index.Begin(context.Background(), app, true)
	if err != nil {
		t.Fatal(err)
	}
	drainCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := index.Withdraw(drainCtx, app.Name, "one"); err == nil {
		t.Fatal("withdrawal reported success with unfinished call")
	}
	if ctx.Err() == nil {
		t.Fatal("withdrawal did not cancel local stream")
	}
	finish()
	finish()
	if err := index.Withdraw(context.Background(), app.Name, "one"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := index.Begin(context.Background(), app, true); err == nil {
		t.Fatal("withdrawn generation admitted")
	}
	index.Observe(app.Name, "two")
	if _, _, err := index.Begin(context.Background(), app, true); err == nil {
		t.Fatal("stale generation replaced newer desired state")
	}
	app.Registration.Generation = "two"
	_, done, err := index.Begin(context.Background(), app, true)
	if err != nil {
		t.Fatal(err)
	}
	done()
}

func TestAdmissionStateRetainsUnfinishedSupersededRequests(t *testing.T) {
	index := NewAdmissions()
	app := manifest.App{Name: "demo", Registration: &manifest.RegistrationIdentity{Generation: "one"}}
	ctx, finish, err := index.Begin(context.Background(), app, true)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if withdrawn, inFlight := index.State(app.Name, "one"); withdrawn || inFlight != 1 || ctx.Err() != nil {
		t.Fatalf("read-only state = %v, %d", withdrawn, inFlight)
	}
	index.Observe(app.Name, "two")
	if withdrawn, inFlight := index.State(app.Name, "one"); withdrawn || inFlight != 1 || ctx.Err() == nil {
		t.Fatalf("superseded request disappeared: %v, %d", withdrawn, inFlight)
	}
	finish()
	if _, inFlight := index.State(app.Name, ""); inFlight != 0 {
		t.Fatalf("finished request still counted: %d", inFlight)
	}
	if err := index.Withdraw(context.Background(), app.Name, "two"); err != nil {
		t.Fatal(err)
	}
	if withdrawn, inFlight := index.State(app.Name, "two"); !withdrawn || inFlight != 0 {
		t.Fatalf("drained state = %v, %d", withdrawn, inFlight)
	}
}
