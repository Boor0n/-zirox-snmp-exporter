package engine

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Boor0n/zirox-snmp-exporter/internal/secret"
	"github.com/Boor0n/zirox-snmp-exporter/internal/snmpx"
	"github.com/Boor0n/zirox-snmp-exporter/internal/snmpx/snmptest"
	"github.com/Boor0n/zirox-snmp-exporter/internal/store"
)

func TestBackoff(t *testing.T) {
	cases := []struct {
		fails int
		want  time.Duration
	}{{0, time.Minute}, {1, time.Minute}, {2, 2 * time.Minute}, {3, 2 * time.Minute}, {4, 2 * time.Minute}, {50, 2 * time.Minute}}
	for _, c := range cases {
		if got := backoff(time.Minute, c.fails); got != c.want {
			t.Errorf("backoff(1m, %d) = %v, want %v", c.fails, got, c.want)
		}
	}
	if got := backoff(20*time.Minute, 3); got != 20*time.Minute {
		t.Errorf("backoff never goes below the interval, got %v", got)
	}
}

func TestResolvePriority(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "z.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key, _ := secret.LoadKey("", filepath.Join(dir, "k"))
	box, _ := secret.New(key)
	e := New(st, box, Options{})
	_ = st.SaveSettings(store.Settings{IntervalSec: 90, TimeoutSec: 5, Retries: 2})
	p := store.PollProfile{Name: "fast", IntervalSec: 6, TimeoutSec: 5, Retries: 2}
	_ = st.SaveProfile(&p)

	if eff := e.Resolve(store.Device{}); eff.Interval != 90*time.Second || eff.Retries != 2 {
		t.Errorf("global: %+v", eff)
	}
	eff := e.Resolve(store.Device{ProfileID: p.ID})
	if eff.Interval != 6*time.Second {
		t.Errorf("profile: %+v", eff)
	}
	// 5s timeout x 3 tries does not fit in a 6s interval: retries dropped, timeout capped.
	if eff.Retries != 0 || eff.Timeout > 4800*time.Millisecond {
		t.Errorf("timeout not clamped: %+v", eff)
	}
	if eff := e.Resolve(store.Device{ProfileID: p.ID, IntervalSec: 30}); eff.Interval != 30*time.Second || eff.Source != "device" {
		t.Errorf("device override: %+v", eff)
	}
	if eff := e.Resolve(store.Device{IntervalSec: 1}); eff.Interval != store.MinIntervalSec*time.Second {
		t.Errorf("minimum not enforced: %+v", eff)
	}
}

func TestScheduledRefresh(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "z.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key, _ := secret.LoadKey("", filepath.Join(dir, "k"))
	box, _ := secret.New(key)
	a := snmptest.Switch(2)
	now := time.Date(2026, 10, 21, 3, 0, 0, 0, time.Local)
	e := New(st, box, Options{
		Dial: func(snmpx.Target) (snmpx.Session, error) { return a.Dial() },
		Now:  func() time.Time { return now },
	})
	enc, _ := box.Encrypt("public")
	c := store.Credential{Name: "c", Version: "2c", Community: enc}
	if err := st.SaveCredential(&c); err != nil {
		t.Fatal(err)
	}
	d := store.Device{Name: "sw", Address: "10.0.0.1", Port: 161, CredentialID: c.ID, Enabled: true}
	if err := st.SaveDevice(&d); err != nil {
		t.Fatal(err)
	}
	if err := e.DiscoverNow(d.ID); err != nil {
		t.Fatal(err)
	}
	// Pretend the last discovery was two days ago.
	d, _ = st.Device(d.ID)
	now = d.LastDiscovery.Add(48 * time.Hour)
	now = time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, time.Local)

	if n := e.AutoRefreshDue(); n != 0 {
		t.Fatalf("scheduled refresh is off by default, started %d", n)
	}
	_ = st.SaveSettings(store.Settings{IntervalSec: 60, TimeoutSec: 5, AutoRefreshHours: 24, AutoRefreshFrom: 1, AutoRefreshTo: 5})
	now = time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
	if n := e.AutoRefreshDue(); n != 0 {
		t.Fatalf("outside the 01-05 window, started %d", n)
	}
	a.Down = true // discovery will fail and keep the old timestamp
	now = time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, time.Local)
	if n := e.AutoRefreshDue(); n != 1 {
		t.Fatalf("due device not refreshed, started %d", n)
	}
	for e.Discovering(d.ID) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := e.AutoRefreshDue(); n != 0 {
		t.Fatalf("a failed device must wait for the next period, started %d", n)
	}
	log, _ := st.AuditLog("scheduled", 10)
	if len(log) != 1 || log[0].Target != "sw" || log[0].User != "system" {
		t.Fatalf("audit log = %+v", log)
	}
}

func TestRefreshWindow(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 1, 1, h, 30, 0, 0, time.Local) }
	cases := []struct {
		from, to, h int
		want        bool
	}{{1, 5, 0, false}, {1, 5, 1, true}, {1, 5, 4, true}, {1, 5, 5, false}, {22, 4, 23, true}, {22, 4, 2, true}, {22, 4, 12, false}, {3, 3, 15, true}}
	for _, c := range cases {
		st := store.Settings{AutoRefreshFrom: c.from, AutoRefreshTo: c.to}
		if got := st.InRefreshWindow(at(c.h)); got != c.want {
			t.Errorf("%02d-%02d at %02d:30 = %v, want %v", c.from, c.to, c.h, got, c.want)
		}
	}
}

func TestRestartAndShiftTriggerRefresh(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "z.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key, _ := secret.LoadKey("", filepath.Join(dir, "k"))
	box, _ := secret.New(key)
	a := snmptest.Switch(2)
	now := time.Date(2026, 11, 12, 3, 0, 0, 0, time.Local)
	e := New(st, box, Options{
		Dial: func(snmpx.Target) (snmpx.Session, error) { return a.Dial() },
		Now:  func() time.Time { return now },
	})
	enc, _ := box.Encrypt("public")
	c := store.Credential{Name: "c", Version: "2c", Community: enc}
	_ = st.SaveCredential(&c)
	d := store.Device{Name: "sw", Address: "10.0.0.1", Port: 161, CredentialID: c.ID, Enabled: true}
	_ = st.SaveDevice(&d)
	wait := func() {
		for e.Discovering(d.ID) {
			time.Sleep(5 * time.Millisecond)
		}
	}

	prev := &Snapshot{OK: true, HasUptime: true, Uptime: 30 * 24 * time.Hour}
	snap := &Snapshot{OK: true, HasUptime: true, Uptime: 3 * time.Minute, At: now}
	e.checkConsistency(d, prev, snap, false)
	wait()
	if want := now.Add(-3 * time.Minute); !snap.LastReboot.Equal(want) {
		t.Errorf("last restart = %v, want %v", snap.LastReboot, want)
	}
	if log, _ := st.AuditLog("automatic refresh", 10); len(log) != 1 || log[0].Details != "device restarted" {
		t.Fatalf("restart did not start a refresh: %+v", log)
	}
	if d2, _ := st.Device(d.ID); d2.LastDiscovery.IsZero() {
		t.Error("refresh did not run")
	}

	// A shift right after is held back by the pause...
	e.checkConsistency(d, snap, &Snapshot{OK: true, Shifted: []string{"Ethernet1/1"}, At: now}, false)
	wait()
	if log, _ := st.AuditLog("automatic refresh", 10); len(log) != 1 {
		t.Fatalf("refresh not rate limited: %d", len(log))
	}
	// ...and runs once the pause is over.
	now = now.Add(autoFixPause)
	e.checkConsistency(d, snap, &Snapshot{OK: true, Shifted: []string{"Ethernet1/1"}, At: now}, false)
	wait()
	if log, _ := st.AuditLog("automatic refresh", 10); len(log) != 2 || log[0].Details != "port numbering changed: Ethernet1/1" {
		t.Fatalf("shift did not start a refresh: %+v", log)
	}

	// A 32-bit sysUpTime wrap after 497 days is not a restart.
	e.checkConsistency(d, &Snapshot{HasUptime: true, Uptime: uptimeWrap - time.Minute}, &Snapshot{HasUptime: true, Uptime: time.Minute, At: now}, false)
	log, _ := st.AuditLog("device restarted", 10)
	n := 0
	for _, l := range log {
		if l.Action == "device restarted" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("wrap counted as restart: %d entries", n)
	}
}

func TestPortRates(t *testing.T) {
	t0 := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	mk := func(name string, v float64) snmpx.Sample { return snmpx.Sample{Name: name, Value: v, Obj: 7} }
	s := &Snapshot{OK: true, At: t0.Add(10 * time.Second), PrevAt: t0,
		Prev: []snmpx.Sample{mk("ifHCInOctets", 1000), mk("ifHCOutOctets", 5000), mk("ifInErrors", 3), mk("ifOutErrors", 0)},
		Samples: []snmpx.Sample{mk("ifHCInOctets", 1000+12_500_000), mk("ifHCOutOctets", 4000), mk("ifInErrors", 5), mk("ifOutErrors", 0),
			mk("ifHighSpeed", 100), {Name: "zirox_cpu_utilization_percent", Value: 5, Obj: 9}},
	}
	r := PortRates(s)
	got := r[7]
	if got.InBps != 10e6 || got.OutBps != 0 || got.ErrPerMin != 12 || got.Util != 10 {
		t.Errorf("rates = %+v", got)
	}
	if _, ok := r[9]; ok {
		t.Error("CPU must not get port rates")
	}
	if len(PortRates(&Snapshot{OK: true, At: t0})) != 0 {
		t.Error("no previous poll, no rates")
	}
}

func TestHistory(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(filepath.Join(dir, "z.db"))
	defer st.Close()
	key, _ := secret.LoadKey("", filepath.Join(dir, "k"))
	box, _ := secret.New(key)
	now := time.Date(2026, 11, 12, 10, 40, 0, 0, time.UTC)
	e := New(st, box, Options{Now: func() time.Time { return now }})
	e.record(1, now.Add(-25*time.Hour), false) // too old, overwritten bucket
	e.record(1, now.Add(-time.Hour), true)
	e.record(1, now.Add(-time.Hour), false)
	e.record(1, now, true)
	h := e.History(1)
	if len(h) != historySlots {
		t.Fatalf("%d buckets", len(h))
	}
	if h[len(h)-1].State() != "ok" || h[len(h)-3].State() != "mixed" || h[0].State() != "none" {
		t.Errorf("states: last %s, -1h %s, first %s", h[len(h)-1].State(), h[len(h)-3].State(), h[0].State())
	}
}

func TestDeletedDeviceIsForgotten(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "z.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key, _ := secret.LoadKey("", filepath.Join(dir, "k"))
	box, _ := secret.New(key)
	e := New(st, box, Options{})
	const id = 42
	e.record(id, time.Now(), true)
	e.deviceLock(id)
	e.mu.Lock()
	e.snaps[id] = &Snapshot{OK: true}
	e.autoFixed[id] = time.Now()
	e.mu.Unlock()

	e.Reload(id) // the device is not in the database any more

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.snaps[id] != nil || e.history[id] != nil || e.locks[id] != nil || !e.autoFixed[id].IsZero() {
		t.Fatalf("state of a deleted device kept: snap=%v history=%v lock=%v", e.snaps[id], e.history[id], e.locks[id])
	}
}

// lab is an engine with one device behind a fake agent and a movable clock.
type lab struct {
	st  *store.Store
	e   *Engine
	a   *snmptest.Agent
	d   store.Device
	now time.Time
}

func newLab(t *testing.T, a *snmptest.Agent) *lab {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "z.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key, _ := secret.LoadKey("", filepath.Join(dir, "k"))
	box, _ := secret.New(key)
	l := &lab{st: st, a: a, now: time.Date(2026, 12, 21, 3, 0, 0, 0, time.Local)}
	l.e = New(st, box, Options{
		Dial: func(snmpx.Target) (snmpx.Session, error) { return a.Dial() },
		Now:  func() time.Time { return l.now },
	})
	enc, _ := box.Encrypt("public")
	c := store.Credential{Name: "c", Version: "2c", Community: enc}
	if err := st.SaveCredential(&c); err != nil {
		t.Fatal(err)
	}
	l.d = store.Device{Name: "sw", Address: "10.0.0.1", Port: 161, CredentialID: c.ID, Enabled: true}
	if err := st.SaveDevice(&l.d); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *lab) wait() {
	for l.e.Discovering(l.d.ID) {
		time.Sleep(2 * time.Millisecond)
	}
}

func TestRestartSeenAfterOutage(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	before := &Snapshot{OK: true, HasUptime: true, Uptime: 5 * time.Minute, At: t0}
	down := &Snapshot{At: t0.Add(10 * time.Minute)}
	down.seenUptime, down.seenAt, _ = before.lastUptime()
	cases := []struct {
		name string
		prev *Snapshot
		up   time.Duration
		at   time.Time
		want bool
	}{
		{"restart hidden by failed polls", down, time.Minute, t0.Add(11 * time.Minute), true},
		{"uptime already above the old one", down, 8 * time.Minute, t0.Add(15 * time.Minute), true},
		{"outage without a restart", down, 20 * time.Minute, t0.Add(15 * time.Minute), false},
		{"normal poll", before, 6 * time.Minute, t0.Add(time.Minute), false},
		{"never seen", &Snapshot{At: t0}, time.Minute, t0.Add(time.Minute), false},
	}
	for _, c := range cases {
		if got := restarted(c.prev, &Snapshot{OK: true, HasUptime: true, Uptime: c.up, At: c.at}); got != c.want {
			t.Errorf("%s: restarted = %v, want %v", c.name, got, c.want)
		}
	}
	wrap := &Snapshot{HasUptime: true, Uptime: uptimeWrap - 2*time.Hour, At: t0}
	if restarted(wrap, &Snapshot{HasUptime: true, Uptime: time.Hour, At: t0.Add(3 * time.Hour)}) {
		t.Error("a wrap of sysUpTime during an outage is not a restart")
	}
}

func TestNextWaitKeepsCadence(t *testing.T) {
	if got := nextWait(10*time.Second, 3*time.Second); got != 7*time.Second {
		t.Errorf("got %v", got)
	}
	if got := nextWait(10*time.Second, time.Minute); got != 2*time.Second {
		t.Errorf("overrun: got %v", got)
	}
}

func TestFirstDiscoveryIsRetried(t *testing.T) {
	a := snmptest.Switch(2)
	a.Down = true
	l := newLab(t, a)
	if l.e.DiscoverNow(l.d.ID) == nil {
		t.Fatal("discovery of a dead device succeeded")
	}
	if n := l.e.FollowUp(); n != 0 {
		t.Fatalf("retried at once: %d", n)
	}
	a.Down = false
	l.now = l.now.Add(firstDiscoveryRetry)
	if n := l.e.FollowUp(); n != 1 {
		t.Fatalf("not retried: %d", n)
	}
	l.wait()
	if d, _ := l.st.Device(l.d.ID); d.LastDiscovery.IsZero() || d.DiscoveryError != "" {
		t.Fatalf("device not discovered: %+v", d)
	}
	if n := l.e.FollowUp(); n != 0 {
		t.Fatalf("a discovered device is retried: %d", n)
	}
}

func TestMissingAfterRestartIsSearchedAgain(t *testing.T) {
	a := snmptest.Switch(3)
	l := newLab(t, a)
	if err := l.e.DiscoverNow(l.d.ID); err != nil {
		t.Fatal(err)
	}
	ids := func() map[string]store.Object {
		m := map[string]store.Object{}
		objs, _ := l.st.Objects(l.d.ID)
		for _, o := range objs {
			m[o.Key] = o
		}
		return m
	}
	orig := ids()["Ethernet1/3"]
	if !orig.Selected {
		t.Fatal("an up port must be ticked")
	}
	// The device restarts; the module with Ethernet1/3 is not up yet.
	a.Delete("1.3.6.1.2.1.2.2.1.2.3")
	l.e.checkConsistency(l.d, &Snapshot{HasUptime: true, Uptime: time.Hour}, &Snapshot{HasUptime: true, Uptime: time.Minute, At: l.now}, false)
	l.wait()
	if o := ids()["Ethernet1/3"]; o.State != store.StateMissing {
		t.Fatalf("state = %q", o.State)
	}
	a.Set("1.3.6.1.2.1.2.2.1.2.3", "Ethernet1/3")
	if n := l.e.FollowUp(); n != 0 {
		t.Fatalf("too early: %d", n)
	}
	l.now = l.now.Add(recheckDelays[0])
	if n := l.e.FollowUp(); n != 1 {
		t.Fatalf("not searched again: %d", n)
	}
	l.wait()
	if o := ids()["Ethernet1/3"]; o.State != store.StateActive || !o.Selected || o.ID != orig.ID {
		t.Fatalf("port not restored with its tick and row: %+v, was %+v", o, orig)
	}
	l.now = l.now.Add(time.Hour)
	if n := l.e.FollowUp(); n != 0 || len(l.e.rechecks) != 0 {
		t.Fatalf("nothing is missing, started %d, planned %d", n, len(l.e.rechecks))
	}
}
