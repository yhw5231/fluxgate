package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
)

type pausingBreakerResetStore struct {
	Store
	deleted chan struct{}
	release chan struct{}
}

func (s *pausingBreakerResetStore) DeleteBreakerStates(ctx context.Context, scopes []breaker.Scope) (int64, error) {
	removed, err := s.Store.DeleteBreakerStates(ctx, scopes)
	close(s.deleted)
	<-s.release
	return removed, err
}

func TestBreakerResetSerializesNewFailuresWithPersistentAndRuntimeState(t *testing.T) {
	persistent := prepareUpstreamStore(t)
	ctx := context.Background()
	if err := persistent.EnsureBreakerSchema(ctx); err != nil {
		t.Fatal(err)
	}
	paused := &pausingBreakerResetStore{Store: persistent, deleted: make(chan struct{}), release: make(chan struct{})}
	adapter, err := NewBreakerAdapter(ctx, paused)
	if err != nil {
		t.Fatal(err)
	}
	scope := breaker.Scope{SiteID: 1, KeyID: "key", Model: "model-a"}
	adapter.Update(scope, func(breaker.State) breaker.State { return breaker.State{ConsecutiveFailures: 3} })
	resetDone := make(chan error, 1)
	go func() {
		_, err := adapter.ResetBreakerStates(ctx, []breaker.Scope{scope})
		resetDone <- err
	}()
	<-paused.deleted
	updateDone := make(chan struct{})
	go func() {
		adapter.Update(scope, func(state breaker.State) breaker.State {
			state.ConsecutiveFailures++
			return state
		})
		close(updateDone)
	}()
	overlapped := false
	select {
	case <-updateDone:
		overlapped = true
	case <-time.After(50 * time.Millisecond):
	}
	close(paused.release)
	if err := <-resetDone; err != nil {
		t.Fatal(err)
	}
	<-updateDone
	if overlapped {
		t.Error("a new failure overtook the reset before its runtime state was cleared")
	}
	runtime := adapter.Snapshot()
	stored, err := persistent.LoadBreakerStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(runtime, stored) || runtime[scope].ConsecutiveFailures != 1 {
		t.Fatalf("runtime = %+v, stored = %+v, want only the new post-reset failure", runtime, stored)
	}
}
