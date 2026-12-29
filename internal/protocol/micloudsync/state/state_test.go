package state_test

import (
	"context"
	"testing"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
)

func TestLockScopeAndCancellation(t *testing.T) {
	s := &statetest.Store{}
	shape := state.M{"rows": state.M{}}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		state.With(t.Context(), s, "one", shape, func(doc state.M) (state.Response, bool) {
			close(started)
			<-release
			return state.OK(nil), false
		})
	}()
	<-started
	defer func() { close(release); <-done }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, tc := range []struct {
		s    *statetest.Store
		path string
	}{{s, "two"}, {&statetest.Store{}, "one"}} {
		r := state.With(ctx, tc.s, tc.path, shape, func(state.M) (state.Response, bool) { return state.OK(nil), false })
		if r.StatusCode != 200 {
			t.Fatal("unrelated document blocked")
		}
	}
	cancel()
	r := state.With(ctx, s, "one", shape, func(state.M) (state.Response, bool) { t.Fatal("cancelled callback"); return state.OK(nil), false })
	if r.StatusCode != 503 {
		t.Fatal("cancelled state")
	}
}

func TestRevisionAndInput(t *testing.T) {
	current := state.M{"tag": "1"}
	if state.Stale(current, "tag", nil, state.M{"tag": 1}) || !state.Stale(current, "tag", state.M{"tag": nil}) {
		t.Fatal("revision check")
	}
	if state.Object(`{"__proto__":1}`) != nil || state.Batch(`[{},null]`) != nil || state.Unpack(state.M{"params": "not-json"}) != nil {
		t.Fatal("malformed accepted")
	}
	if state.Valid(state.M{"rows": state.M{}, "counter": "5"}, state.M{"rows": state.M{}, "counter": 0}) {
		t.Fatal("counter string")
	}
}
