package appbackup

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/huali/m2od/internal/ledger"
)

const SchedulerPath = "appbackup/scheduler.json"

var schedulerMu, running sync.Mutex
var moduleRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]*$`)
var ErrDisallowed = errors.New("DISALLOWED_MODULE")
var errScheduler = errors.New("INVALID_MODULE")

func IsAllowedSchedulerModule(name string) bool { return moduleRE.MatchString(name) && pkgKey(name) }

type lease struct {
	Start int64 `json:"acquiredAt"`
	End   int64 `json:"expiresAt"`
}

type module struct {
	Enabled  bool   `json:"enabled"`
	Interval int64  `json:"intervalMs"`
	Success  *int64 `json:"lastSuccessAt"`
	Attempt  *int64 `json:"lastAttemptAt"`
	Failures int    `json:"failures"`
	Due      int64  `json:"nextDueAt"`
	Lease    *lease `json:"lease"`
}

func (m *module) UnmarshalJSON(raw []byte) error {
	if !required(raw, "enabled", "intervalMs", "failures", "nextDueAt") {
		return errScheduler
	}
	var row map[string]json.RawMessage
	if json.Unmarshal(raw, &row) != nil || row["lastAttemptAt"] == nil || row["lastSuccessAt"] == nil || row["lease"] == nil {
		return errScheduler
	}
	if v := row["lease"]; string(v) != "null" && !required(v, "acquiredAt", "expiresAt") {
		return errScheduler
	}
	type plain module
	return json.Unmarshal(raw, (*plain)(m))
}

func (m *module) valid() bool {
	return m != nil && m.Interval >= 900000 && validTime(m.Interval) && validTime(m.Due) && validTime(int64(m.Failures)) &&
		(m.Attempt == nil || validTime(*m.Attempt)) &&
		(m.Success == nil || validTime(*m.Success)) &&
		(m.Lease == nil || m.Attempt != nil && m.Lease.Start == *m.Attempt && m.Lease.End > m.Lease.Start && validTime(m.Lease.End))
}

func (m *module) due(n int64) bool {
	return m != nil && m.Enabled && n >= m.Due &&
		(m.Attempt == nil || n >= *m.Attempt) &&
		(m.Success == nil || n >= *m.Success) &&
		(m.Lease == nil || n >= m.Lease.End)
}

type Conditions struct {
	KillSwitch, Charging, Unmetered bool
	BatteryPct                      int
}

type Runner func(context.Context, string) error
type CloudScheduler struct {
	Store                        ledger.JSONStore
	Clock                        func() int64
	Runner                       Runner
	Constraints                  func(context.Context, string) (Conditions, error)
	MinBatteryPct                int
	LeaseMS, RetryMS, MaxRetryMS int64
	allow                        map[string]bool
}

// No background goroutine or implicit configuration. A module must be
// explicitly enabled, and the caller drives Tick.
func NewCloudScheduler(store ledger.JSONStore, runner Runner, allowlist []string) (*CloudScheduler, error) {
	if runner == nil || store == nil {
		return nil, errScheduler
	}
	s := &CloudScheduler{
		Store:         store,
		Clock:         func() int64 { return time.Now().UnixMilli() },
		Runner:        runner,
		MinBatteryPct: 20,
		LeaseMS:       3600000,
		RetryMS:       60000,
		MaxRetryMS:    3600000,
	}
	if allowlist != nil {
		s.allow = map[string]bool{}
		for _, name := range allowlist {
			if !IsAllowedSchedulerModule(name) {
				return nil, ErrDisallowed
			}
			s.allow[name] = true
		}
	}
	return s, nil
}

func (s *CloudScheduler) allowed(n string) bool {
	return IsAllowedSchedulerModule(n) && (s.allow == nil || s.allow[n])
}

type modules map[string]*module

func (s *CloudScheduler) update(ctx context.Context, fn func(modules, int64) bool) error {
	schedulerMu.Lock()
	defer schedulerMu.Unlock()
	if s.MinBatteryPct < 0 ||
		s.MinBatteryPct > 100 ||
		s.LeaseMS <= 0 ||
		s.RetryMS <= 0 ||
		s.MaxRetryMS < s.RetryMS ||
		s.Runner == nil ||
		s.Clock == nil {
		return errScheduler
	}
	var d struct {
		Modules modules `json:"modules"`
	}
	found, e := s.Store.GetJSON(ctx, SchedulerPath, &d)
	if e != nil {
		return e
	}
	if !found {
		d.Modules = modules{}
	}
	if d.Modules == nil {
		return errScheduler
	}
	for k, v := range d.Modules {
		if IsAllowedSchedulerModule(k) && !v.valid() {
			return errScheduler
		}
	}
	n := s.Clock()
	if !validTime(n) {
		return errScheduler
	}
	if fn(d.Modules, n) {
		for k, v := range d.Modules {
			if IsAllowedSchedulerModule(k) && !v.valid() {
				return errScheduler
			}
		}
		if e = s.Store.PutJSONAtomic(ctx, SchedulerPath, d); e != nil {
			return e
		}
	}
	return nil
}

// Configure takes milliseconds; zero preserves the previous or daily interval.
func (s *CloudScheduler) Configure(ctx context.Context, name string, enabled bool, intervalMS int64) error {
	if !s.allowed(name) {
		return ErrDisallowed
	}
	return s.update(ctx, func(rows modules, n int64) bool {
		m := rows[name]
		if m == nil {
			m = &module{Interval: 86400000, Due: n}
			rows[name] = m
		}
		if intervalMS != 0 && intervalMS != m.Interval {
			m.Interval = intervalMS
			if m.Success != nil && m.Failures == 0 && m.Lease == nil {
				m.Due = *m.Success + intervalMS
			}
		}
		m.Enabled = enabled
		return true
	})
}

type TickResult struct {
	Busy    bool
	Results map[string]string
}

func (s *CloudScheduler) Tick(ctx context.Context) (TickResult, error) {
	result := TickResult{Results: map[string]string{}}
	if !running.TryLock() {
		result.Busy = true
		return result, nil
	}
	defer running.Unlock()
	var list []string
	e := s.update(ctx, func(rows modules, n int64) bool {
		for _, k := range names(rows) {
			if s.allowed(k) && rows[k].due(n) {
				list = append(list, k)
			}
		}
		return false
	})
	if e != nil {
		return result, e
	}
	for _, name := range list {
		if !s.allowed(name) {
			continue
		}
		if s.Constraints != nil {
			c, e := s.Constraints(ctx, name)
			if e != nil || c.KillSwitch || !c.Charging || !c.Unmetered || c.BatteryPct < s.MinBatteryPct || c.BatteryPct > 100 {
				result.Results[name] = "blocked"
				continue
			}
		}
		start := int64(-1)
		e = s.update(ctx, func(rows modules, n int64) bool {
			m := rows[name]
			if !s.allowed(name) || !m.due(n) {
				return false
			}
			start = n
			m.Attempt = &n
			m.Lease = &lease{n, n + s.LeaseMS}
			return true
		})
		if e != nil {
			return result, e
		}
		if start < 0 {
			result.Results[name] = "skipped"
			continue
		}
		success := s.Runner(ctx, name) == nil
		e = s.update(ctx, func(rows modules, n int64) bool {
			m := rows[name]
			if m == nil || m.Lease == nil || m.Lease.Start != start {
				result.Results[name] = "superseded"
				return false
			}
			end := max(n, start)
			m.Lease = nil
			if success {
				m.Failures = 0
				m.Success = &end
				m.Due = end + m.Interval
				result.Results[name] = "success"
			} else {
				m.Failures++
				m.Due = end + delay(s.RetryMS, s.MaxRetryMS, m.Failures)
				result.Results[name] = "failed"
			}
			return true
		})
		if e != nil {
			return result, e
		}
	}
	return result, nil
}
