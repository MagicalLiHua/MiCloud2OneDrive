package status

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/huali/m2od/internal/provider"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
)

const base = "/mic/status/v2"

func TestOverview(t *testing.T) {
	h := &QuotaHandler{Store: &statetest.Store{}}
	call := func(sub string) object { return statetest.Call(t, h, "POST", base+sub, nil, 200) }
	for _, sub := range []string{"", "/user/quota", "/user/overview", "/user/level"} {
		b := call(sub)
		d := state.Map(b["data"])
		if state.Int(b["ts"]) <= 0 || b["ts"] != d["ts"] || d["vipName"] != vipName {
			t.Fatal(sub)
		}
		if sub != "/user/level" && (len(state.Map(state.Map(d["quota"])["items"])) != 0 || d["YearlyPackageType"] != level) {
			t.Fatal("empty breakdown")
		}
	}
	for _, bd := range []Breakdown{{100, 20, 30}, {-1, 400, 50}, {0, 0, 0}} {
		h.Breakdown = func() *Breakdown { return &bd }
		d := state.Map(call("/user/overview")["data"])
		items := state.Map(state.Map(d["quota"])["items"])
		rows := d["ItemInfoList"].([]object)
		var sum int64
		for i, v := range rows {
			sum += v["Used"].(int64)
			if bd.GalleryBytes == 100 {
				key := []string{"gallery", "recorder", "appbackup", "drive"}[i]
				if v["Name"] != []string{"GalleryImage", "Recorder", "AppList", "Drive"}[i] || state.Map(items[key])["used"] != v["Used"] {
					t.Fatal(key)
				}
			}
		}
		if len(items) != len(rows) || sum != d["Used"] || sum != 250 {
			t.Fatal("inconsistent quota")
		}
	}
	for _, sub := range []string{"privilege/info", "family/quota/used", "scene/config", "homepage/scene/config", "advoperation/pull/operationlist", "cloud/control/config", "banners", "gallery/transfer/check"} {
		call("/user/" + sub)
	}
	if state.Map(statetest.Call(t, h, "GET", base+"/user/videoplay/level", nil, 200)["data"])["level"] != "SPECIAL_ACTIVE" {
		t.Fatal("level")
	}
	if _, ok := h.Handle(t.Context(), "POST", base+"/user/videoplay/level", nil, ""); ok {
		t.Fatal("wrong method")
	}
}

func TestRecordsFilter(t *testing.T) {
	n, r := int64(-1), int64(34)
	h := &QuotaHandler{RecordCounts: func() *RecordCounts { return &RecordCounts{&GalleryCounts{22, 3}, &r, &n} }}
	for filter, want := range map[string]string{"": "gallery,recorder,note", "{": "gallery,recorder,note", `["gallery"]`: "gallery", `["note","recorder"]`: "recorder,note", "[]": ""} {
		d := state.Map(statetest.Call(t, h, "GET", base+"/user/records/detail", object{"types": filter}, 200)["data"])
		if d["total"] != 0 || len(d["records"].([]any)) != 0 || len(d["list"].([]any)) != 0 {
			t.Fatal("legacy fields")
		}
		var got []string
		for _, row := range d["countList"].([]object) {
			typ := row["type"].(string)
			got = append(got, typ)
			if typ == "gallery" {
				if row["mediaCount"] != "22" || row["videoCount"] != "3" {
					t.Fatal("gallery")
				}
			} else if row["count"] != map[string]string{"recorder": "34", "note": "0"}[typ] {
				t.Fatal(typ)
			}
		}
		if strings.Join(got, ",") != want {
			t.Fatal(filter)
		}
	}
}

func TestDashboard(t *testing.T) {
	const marker = "synthetic-marker"
	const now = 6000000
	src := object{"services": object{"micloudd": object{"ok": false, "version": marker}, "cloudpierd": object{"ok": true, "version": "v2.3.4", "uptimeMs": marker}},
		"sync": object{"mode": marker, "killSwitch": true}, "gallery": object{"items": object{marker: object{"status": "custom"}, "b": object{"status": "pending", "createdAt": 1}, "d": object{"status": "deleted"}, "c": object{"status": "failed"}}, "albums": object{}},
		"quota": object{"total": 1000, "used": 951}, "auth": object{"expiresAt": now + 600000, "token": marker}, "graphRoot": object{"ttlMs": -1}, "cache": object{"bytes": 2, "maxBytes": 2, "hitRatio": marker}, "alerts": []any{marker}}
	src["loop"] = src
	h := &DashboardHandler{Clock: func() int64 { return now }, Source: func(context.Context) (object, error) { return src, nil }}
	path := "/status/dashboard"
	if _, ok := h.Handle(t.Context(), "POST", path, nil, ""); ok {
		t.Fatal("method")
	}
	body := statetest.Call(t, h, "GET", path, nil, 200)
	raw, e := json.Marshal(body)
	if e != nil || strings.Contains(string(raw), marker) {
		t.Fatal("leak")
	}
	d := state.Map(body["data"])
	if len(d) != 8 || state.Map(d["quota"])["freeBytes"] != int64(49) || state.Map(d["gallery"])["liveItems"] != 1 {
		t.Fatal("projection")
	}
	levels := map[string]any{}
	for _, a := range d["alerts"].([]object) {
		levels[a["code"].(string)] = a["severity"]
	}
	for code, sev := range map[string]string{"MICLOUDD_DOWN": "critical", "KILL_SWITCH": "critical", "AUTH_TTL": "warn", "GRAPH_ROOT_TTL": "critical", "CACHE_FULL": "warn", "GALLERY_STUCK": "warn", "GALLERY_FAILED": "warn", "QUOTA_LOW": "warn"} {
		if levels[code] != sev {
			t.Fatal(code)
		}
	}
	h.Source = func(context.Context) (object, error) { return nil, errors.New(marker) }
	b := statetest.Call(t, h, "GET", path, nil, 503)
	if len(b) != 3 || b["description"] != "DASHBOARD_UNAVAILABLE" {
		t.Fatal("error not opaque")
	}
}

func TestUnknownQuotaIsNotFull(t *testing.T) {
	for _, known := range []bool{false, true} {
		q := provider.QuotaInfo{Backend: "webdav", Used: 5}
		if known {
			q.Total = 5
		}
		if QuotaKnown(q) != known {
			t.Fatal("wrong quota classification")
		}
		d := BuildDashboardSnapshot(object{"quota": object{"quotaKnown": QuotaKnown(q), "total": q.Total, "used": q.Used, "remaining": q.Remaining}}, 1, 10)
		raw, _ := json.Marshal(d["alerts"])
		if strings.Contains(string(raw), "QUOTA_FULL") != known {
			t.Fatal("wrong alert")
		}
		if !known && state.Map(d["quota"])["freeBytes"] != nil {
			t.Fatal("invented free sample")
		}
		native := (&QuotaHandler{}).overview(q)
		if (state.Map(native["quota"])["warn"] == "full") != known {
			t.Fatal("native warning")
		}
	}
}
