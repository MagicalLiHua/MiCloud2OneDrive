package status

import (
	"context"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

// Source must return already collected samples; no auth or storage refresh.
type DashboardHandler struct {
	Source func(context.Context) (map[string]any, error)
	Clock  func() int64
}

var version = regexp.MustCompile(`^v?[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}(?:-(?:cloudpier|dev|alpha|beta|rc[0-9]{1,3}))?$`)

func count(v any) any {
	if state.Count(v) {
		return state.Int(v)
	}
	return nil
}

func boolean(v any) any {
	if b, ok := v.(bool); ok {
		return b
	}
	return nil
}

func galleryCounts(g object, now, threshold int64) object {
	keys := []string{"liveItems", "pendingItems", "albums", "failedItems", "stuckItems"}
	out := object{}
	items, albums := state.Map(g["items"]), state.Map(g["albums"])
	if items == nil || albums == nil {
		for _, key := range keys {
			out[key] = nil
		}
		return out
	}
	counts := map[string]int{}
	for _, v := range albums {
		if a := state.Map(v); a != nil && a["status"] != "deleted" && a["status"] != "purged" {
			counts["albums"]++
		}
	}
	for _, v := range items {
		item := state.Map(v)
		if item == nil {
			continue
		}
		switch item["status"] {
		case nil, "", "custom", "live":
			counts["liveItems"]++
		case "failed":
			counts["failedItems"]++
		case "pending", "temp", "uploading":
			counts["pendingItems"]++
			for _, key := range []string{"pendingSince", "updatedAt", "createdAt"} {
				if since := count(item[key]); since != nil {
					if now-since.(int64) > threshold {
						counts["stuckItems"]++
					}
					break
				}
			}
		}
	}
	for _, key := range keys {
		out[key] = counts[key]
	}
	return out
}

// BuildDashboardSnapshot never marshals the source or forwards free-form
// strings, nested values or alerts. All alert codes are generated here.
func BuildDashboardSnapshot(input map[string]any, now, stuckAfterMs int64) map[string]any {
	alerts := []object{}
	add := func(severity, code string) { alerts = append(alerts, object{"severity": severity, "code": code}) }
	services := object{}
	unknown := false
	for _, name := range []string{"micloudd", "cloudpierd"} {
		s := state.Map(state.Map(input["services"])[name])
		ok := boolean(s["ok"])
		var ver any
		if v, yes := s["version"].(string); yes && version.MatchString(v) {
			ver = v
		}
		services[name] = object{"ok": ok, "version": ver, "uptimeMs": count(s["uptimeMs"])}
		if ok == false {
			add("critical", strings.ToUpper(name)+"_DOWN")
		}
		unknown = unknown || ok == nil
	}
	if unknown {
		add("warn", "SERVICE_UNKNOWN")
	}
	sync := state.Map(input["sync"])
	mode, _ := sync["mode"].(string)
	switch mode {
	case "rows", "albums", "all", "steady":
	default:
		mode = "off"
	}
	kill := boolean(sync["killSwitch"])
	if kill == true {
		add("critical", "KILL_SWITCH")
	} else if mode == "off" {
		add("info", "SYNC_OFF")
	}
	gallery := galleryCounts(state.Map(input["gallery"]), now, stuckAfterMs)
	if gallery["liveItems"] == nil {
		add("warn", "GALLERY_UNKNOWN")
	}
	if state.Int(gallery["failedItems"]) > 0 {
		add("warn", "GALLERY_FAILED")
	}
	if state.Int(gallery["stuckItems"]) > 0 {
		add("warn", "GALLERY_STUCK")
	}
	q := state.Map(input["quota"])
	sample := func(a, b string) any {
		if q[a] != nil {
			return count(q[a])
		}
		return count(q[b])
	}
	total, used, free := sample("totalBytes", "total"), sample("usedBytes", "used"), sample("freeBytes", "remaining")
	known := q["quotaKnown"] != false && (total != nil || free != nil)
	if !known {
		total, free = nil, nil
	}
	var percent any
	if total != nil && used != nil {
		t, u := total.(int64), used.(int64)
		if free == nil {
			free = max(0, t-u)
		}
		if t > 0 {
			percent = min(100, math.Round(float64(u)/float64(t)*10000)/100)
		}
	}
	if free == int64(0) {
		add("critical", "QUOTA_FULL")
	} else if free != nil && state.Int(total) > 0 && float64(state.Int(free))/float64(state.Int(total)) < 0.05 {
		add("warn", "QUOTA_LOW")
	}
	lifetime := func(key, code string) object {
		s := state.Map(input[key])
		var ttl any
		if exp := count(s["expiresAt"]); exp != nil {
			ttl = max(0, exp.(int64)-now)
		} else if n, ok := state.Number(s["ttlMs"]); ok && math.Trunc(n) == n {
			if _, str := s["ttlMs"].(string); !str {
				ttl = max(0, int64(n))
			}
		}
		if ttl != nil && ttl.(int64) < 1800000 {
			severity := "warn"
			if ttl.(int64) < 600000 {
				severity = "critical"
			}
			add(severity, code)
		}
		return object{"ttlMs": ttl}
	}
	auth, root := lifetime("auth", "AUTH_TTL"), lifetime("graphRoot", "GRAPH_ROOT_TTL")
	if configured, ok := state.Map(input["auth"])["configured"].(bool); ok {
		auth["configured"] = configured
	}
	c := state.Map(input["cache"])
	cache := object{"bytes": count(c["bytes"]), "maxBytes": count(c["maxBytes"])}
	if n, ok := state.Number(c["hitRatio"]); ok && n >= 0 && n <= 1 {
		if _, str := c["hitRatio"].(string); !str {
			cache["hitRatio"] = n
		}
	}
	if cap := state.Int(cache["maxBytes"]); cap > 0 && state.Int(cache["bytes"]) >= cap {
		add("warn", "CACHE_FULL")
	}
	return object{"services": services, "sync": object{"mode": mode, "killSwitch": kill}, "gallery": gallery, "quota": object{"quotaKnown": known, "totalBytes": total, "usedBytes": used, "freeBytes": free, "percentUsed": percent}, "auth": auth, "graphRoot": root, "cache": cache, "alerts": alerts}
}

func (h *DashboardHandler) Handle(ctx context.Context, method, pathname string, params object, origin string) (r Response, handled bool) {
	if method != "GET" || pathname != "/status/dashboard" {
		return Response{}, false
	}
	unavailable := state.Error(503, "DASHBOARD_UNAVAILABLE")
	defer func() {
		if recover() != nil {
			r, handled = unavailable, true
		}
	}()
	if h.Source == nil {
		return unavailable, true
	}
	snapshot, e := h.Source(ctx)
	if e != nil {
		return unavailable, true
	}
	now := time.Now().UnixMilli()
	if h.Clock != nil {
		now = h.Clock()
	}
	if !state.Count(now) {
		return unavailable, true
	}
	return timed(BuildDashboardSnapshot(snapshot, now, 3600000), now), true
}
