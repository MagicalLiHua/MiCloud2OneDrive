package httpapi

import (
	"testing"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func TestGalleryOptionsHotToggle(t *testing.T) {
	f := setup(t, false)
	st := f.get("/local/admin/status")
	gal := state.Map(state.Map(st["config"])["gallery"])
	if gal["ownerEdits"] != false {
		t.Fatalf("expected default ownerEdits=false, got %v", gal["ownerEdits"])
	}
	// Reject invalid types and extra fields.
	f.post("/local/admin/gallery/options", state.M{"ownerEdits": "yes"}, 400)
	f.post("/local/admin/gallery/options", state.M{"ownerEdits": true, "extra": 1}, 400)
	f.post("/local/admin/gallery/options", state.M{}, 400)

	// Enable OwnerEdits live and verify status reflects it.
	res := f.post("/local/admin/gallery/options", state.M{"ownerEdits": true}, 200)
	if res["ownerEdits"] != true {
		t.Fatalf("expected ownerEdits=true in response, got %v", res)
	}
	st2 := f.get("/local/admin/status")
	if state.Map(state.Map(st2["config"])["gallery"])["ownerEdits"] != true {
		t.Fatalf("expected status ownerEdits=true after hot toggle")
	}

	// Disable again cleanly.
	res2 := f.post("/local/admin/gallery/options", state.M{"ownerEdits": false}, 200)
	if res2["ownerEdits"] != false {
		t.Fatalf("expected ownerEdits=false in response, got %v", res2)
	}
}
