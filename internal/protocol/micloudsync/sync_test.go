package micloudsync

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
)

const contacts = "/mic/contact/v3/user"
const sms = "/mic/sms/v3/user"

func data(b obj) obj { return state.Map(b["data"]) }

func TestContacts(t *testing.T) {
	s := &statetest.Store{}
	h := &Handler{Store: s}
	call := func(method, path string, p obj, code int) obj {
		return statetest.Call(t, h, method, contacts+path, p, code)
	}
	batch := obj{"batchContent": `[{"path":"/full","params":{"entry":{"type":"contact","content":{"label":"a"}},"ckey":"c"}},{"entry":{"type":"group","content":{"label":"b"}}}]`}
	list := data(call("POST", "/full/batch", batch, 200))["list"].([]obj)
	row := data(list[0])
	nested := state.Map(state.Map(row["entry"])["content"])
	if row["ckey"] != "c" || nested["tag"] != "1" || nested["id"] != "500001" {
		t.Fatal("contact envelope")
	}
	page := data(call("GET", "/full", obj{"limit": "1"}, 200))
	tail := data(call("GET", "/full", obj{"syncTag": page["syncTag"]}, 200))
	if page["lastPage"] != false || tail["syncTag"] != "2" || tail["lastPage"] != true || len(tail["entries"].([]obj)) != 1 {
		t.Fatal("cursor")
	}
	call("POST", "/full/500001", obj{"entry": obj{"content": nested}}, 200)
	stale := call("POST", "/full/500001/delete", obj{"ckey": "k", "tag": "1"}, 409)
	if data(stale)["ckey"] != "k" || state.Map(stale["conflictEntry"])["tag"] != "3" {
		t.Fatal("conflict")
	}
	deleted := data(call("POST", "/full/500001/delete", obj{"tag": "3"}, 200))
	if state.Map(state.Map(deleted["entry"])["content"])["status"] != "deleted" {
		t.Fatal("tombstone")
	}
	call("POST", "/full/500001", obj{"entry": obj{"tag": "4"}}, 409)
	call("POST", "/batch", obj{"batchContent": []obj{{"entry": obj{"type": "contact"}}, {"path": "/full/merge"}}}, 501)
	call("POST", "/batch", obj{"batchContent": []obj{{"entry": obj{"type": "contact"}}, {"path": "/full/%2f"}}}, 400)
	if s.Writes != 3 {
		t.Fatal("partial save")
	}
	statetest.Call(t, h, "GET", "/mic/card/v4.1/full", nil, 200)
}

func TestConcurrentColdHandlers(t *testing.T) {
	s := &statetest.Store{}
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Go(func() {
			r, _ := (&Handler{Store: s}).Handle(t.Context(), "POST", contacts+"/full", obj{"entry": obj{"index": i}}, "")
			if r.StatusCode != 200 {
				t.Error("write")
			}
		})
	}
	wg.Wait()
	h := &Handler{Store: s}
	d := data(statetest.Call(t, h, "GET", contacts+"/full", nil, 200))
	if len(d["entries"].([]obj)) != 40 || d["syncTag"] != "40" {
		t.Fatal("lost update")
	}
	s.FailRead = true
	body := statetest.Call(t, h, "POST", contacts+"/full", obj{"data": obj{"type": "group"}}, 503)
	raw, _ := json.Marshal(body)
	if bytes.Contains(raw, []byte("synthetic-marker")) {
		t.Fatal("provider error leaked")
	}
	s.FailRead = false
	s.FailWrite = true
	statetest.Call(t, h, "POST", contacts+"/full", obj{"data": obj{"type": "group"}}, 503)
	s.FailWrite = false
	if data(statetest.Call(t, h, "GET", contacts+"/full", nil, 200))["syncTag"] != "40" {
		t.Fatal("dirty state")
	}
	s.Docs["sync/contacts.json"] = []byte(`{"entries":{}}`)
	statetest.Call(t, h, "POST", contacts+"/full", obj{"type": "group"}, 502)
	if s.Writes != 40 {
		t.Fatal("overwrote corrupt doc")
	}
}

func TestLegacy(t *testing.T) {
	s := &statetest.Store{}
	h := &Handler{Store: s, Legacy: true}
	post := func(path string, p obj, code int) obj { return statetest.Call(t, h, "POST", sms+path, p, code) }
	post("/bindId/11/full", obj{"body": "test"}, 503)
	post("/full/batch", obj{"batchContent": []obj{{"params": obj{"entry": obj{"id": "7"}}}}}, 503)
	if s.Writes != 0 {
		t.Fatal("legacy downgrade")
	}
	items := []obj{{"path": "/mic/sms/v3.1/user/full", "params": obj{"content": obj{"body": "sample", "status": 0}}}, {"path": "/priaddr", "entry": obj{"date": 0, "recipients": "sample"}}, {"path": "/stickythread", "entry": obj{"date": 0, "recipients": "sample"}}}
	list := data(post("/full/batch", obj{"batchContent": items}, 200))["list"].([]obj)
	for _, b := range list {
		if data(b)["tag"] != "1" {
			t.Fatal("side table cursor")
		}
	}
	post("/full", obj{"content": obj{"id": "500001", "tag": "1", "body": "change"}}, 200)
	post("/full", obj{"content": obj{"id": "500001", "tag": "1", "body": "stale"}}, 409)
	del := data(post("/priaddr/500001/delete", nil, 200))
	if state.Has(del, "entry") {
		t.Fatal("native delete")
	}
	if data(statetest.Call(t, h, "GET", sms+"/stickythread", nil, 200))["syncTag"] != "1" {
		t.Fatal("shared cursor")
	}
}

func TestScoped(t *testing.T) {
	s := &statetest.Store{}
	h := &Handler{Store: s}
	a, b := sms+"/bindId/11/full", sms+"/bindId/22/full"
	call := func(method, path string, p obj, code int) obj {
		return data(statetest.Call(t, h, method, path, p, code))
	}
	call("GET", a, nil, 503)
	h.Policy = &Policy{SMS: true, CallLog: true, Bindings: map[int]string{0: "11", 1: "22"}}
	p := obj{"entry": obj{"id": "7", "sample": 1}, "ckey": "fixture"}
	call("POST", a, state.Merge(p, obj{"simSlot": 1}), 409)
	call("POST", a, state.Merge(p, obj{"packageName": "other"}), 403)
	call("POST", a, state.Merge(p, obj{"simSlot": "0"}), 400)
	call("POST", a+"/batch", obj{"batchContent": []obj{p, {"path": "/bindId/22/full", "entry": obj{"id": 8}}}}, 409)
	call("POST", a, p, 200)
	call("POST", a, p, 200)
	if s.Writes != 1 {
		t.Fatal("non-idempotent retry")
	}
	call("POST", sms+"/full", obj{"id": 7, "simSlot": 1, "sample": 2}, 200)
	for _, key := range []string{"bindId", "simSlot", "ckey", "fixture"} {
		if bytes.Contains(s.Docs["sync/sms-v2.json"], []byte(key)) {
			t.Fatal("persisted routing field")
		}
	}
	if state.Int(state.Map(call("GET", a+"/7", nil, 200)["entry"])["sample"]) != 1 {
		t.Fatal("isolation")
	}
	call("POST", a, obj{"id": "7", "sample": 3}, 409)
	for _, v := range []int{1, 0, 2} {
		r := h.Acknowledge(t.Context(), "sms", "sms", "11", v)
		if (v == 1) != (r.StatusCode == 200) {
			t.Fatal("ack bounds")
		}
	}
	if len(call("GET", a, nil, 200)["entries"].([]obj)) != 0 || len(call("GET", b, nil, 200)["entries"].([]obj)) != 1 {
		t.Fatal("checkpoint isolation")
	}
	call("POST", a, obj{"id": "7", "tag": "1", "sample": 3}, 200)
	call("POST", a+"/7/delete", obj{"tag": 2}, 200)
	if call("GET", a, nil, 200)["entries"].([]obj)[0]["deleted"] != true {
		t.Fatal("delete")
	}
	calls := "/mic/phonecall/v2/user/bindId/11/full/batch"
	result := call("POST", calls, obj{"batchContent": []obj{{"entry": obj{"id": "7", "duration": 1}}, {"path": "/full/7/delete", "params": obj{"ckey": "b", "entry": obj{"id": "7", "tag": 1}}}}}, 200)
	last := data(result["list"].([]obj)[1])
	if state.Has(last, "entry") || last["ckey"] != "b" {
		t.Fatal("native delete")
	}
}

func TestMMS(t *testing.T) {
	s := &statetest.Store{}
	h := &Handler{Store: s, Parts: s, Policy: &Policy{SMS: true}}
	path := sms + "/bindId/11/mms"
	payload := []byte{1, 2, 3}
	hash := fmt.Sprintf("%x", sha256.Sum256(payload))
	part := obj{"id": "a", "size": 3, "mimeType": "audio/amr", "bytes": payload, "sha256": hash}
	send := func(v any, code int) {
		statetest.Call(t, h, "POST", path, obj{"id": 7, "parts": []obj{state.Merge(part, obj{"bytes": v})}}, code)
	}
	send("AQID", 422)
	send([]byte{3, 2, 1}, 422)
	send(payload, 200)
	if bytes.Contains(s.Docs["sync/sms-v2.json"], []byte("bytes")) {
		t.Fatal("embedded binary")
	}
	statetest.Call(t, h, "GET", path, nil, 200)
	s.Bytes["sync/mms-parts/"+hash] = []byte{3, 2, 1}
	statetest.Call(t, h, "GET", path, nil, 502)
	send(payload, 502)
}
