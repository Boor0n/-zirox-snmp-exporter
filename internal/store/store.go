// Package store keeps devices, credentials, poll profiles and discovered
// objects in SQLite.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS credentials (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	name          TEXT NOT NULL UNIQUE,
	version       TEXT NOT NULL,
	community     TEXT NOT NULL DEFAULT '',
	v3_user       TEXT NOT NULL DEFAULT '',
	v3_level      TEXT NOT NULL DEFAULT '',
	v3_auth_proto TEXT NOT NULL DEFAULT '',
	v3_auth_pass  TEXT NOT NULL DEFAULT '',
	v3_priv_proto TEXT NOT NULL DEFAULT '',
	v3_priv_pass  TEXT NOT NULL DEFAULT '',
	v3_context    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS poll_profiles (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	name           TEXT NOT NULL UNIQUE,
	interval_sec   INTEGER NOT NULL,
	timeout_sec    INTEGER NOT NULL DEFAULT 5,
	retries        INTEGER NOT NULL DEFAULT 1,
	auto_select_up INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS devices (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	name            TEXT NOT NULL UNIQUE,
	address         TEXT NOT NULL,
	port            INTEGER NOT NULL DEFAULT 161,
	credential_id   INTEGER NOT NULL REFERENCES credentials(id),
	profile_id      INTEGER REFERENCES poll_profiles(id) ON DELETE SET NULL,
	interval_sec    INTEGER NOT NULL DEFAULT 0,
	group_name      TEXT NOT NULL DEFAULT '',
	enabled         INTEGER NOT NULL DEFAULT 1,
	sys_name        TEXT NOT NULL DEFAULT '',
	sys_descr       TEXT NOT NULL DEFAULT '',
	sys_object_id   TEXT NOT NULL DEFAULT '',
	last_discovery  INTEGER NOT NULL DEFAULT 0,
	discovery_error TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS objects (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	device_id   INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
	kind        TEXT NOT NULL,
	key         TEXT NOT NULL,
	idx         TEXT NOT NULL,
	name        TEXT NOT NULL DEFAULT '',
	descr       TEXT NOT NULL DEFAULT '',
	alias       TEXT NOT NULL DEFAULT '',
	if_type     INTEGER NOT NULL DEFAULT 0,
	speed_mbps  INTEGER NOT NULL DEFAULT 0,
	oper_status INTEGER NOT NULL DEFAULT 0,
	factor      REAL NOT NULL DEFAULT 1,
	selected    INTEGER NOT NULL DEFAULT 0,
	state       TEXT NOT NULL DEFAULT 'active',
	UNIQUE(device_id, kind, key)
);
CREATE INDEX IF NOT EXISTS objects_device ON objects(device_id);
CREATE TABLE IF NOT EXISTS audit_log (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	at      INTEGER NOT NULL,
	user    TEXT NOT NULL,
	action  TEXT NOT NULL,
	target  TEXT NOT NULL DEFAULT '',
	details TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS audit_log_at ON audit_log(at);
CREATE TABLE IF NOT EXISTS users (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT NOT NULL UNIQUE,
	pw_hash    TEXT NOT NULL,
	role       TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS api_tokens (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT NOT NULL UNIQUE,
	hash       TEXT NOT NULL UNIQUE,
	role       TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	last_used  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS custom_oids (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	name        TEXT NOT NULL UNIQUE,
	help        TEXT NOT NULL DEFAULT '',
	oid         TEXT NOT NULL,
	mode        TEXT NOT NULL,
	name_oid    TEXT NOT NULL DEFAULT '',
	counter     INTEGER NOT NULL DEFAULT 0,
	scale       REAL NOT NULL DEFAULT 1,
	auto_select INTEGER NOT NULL DEFAULT 1
);
`

// Object states.
const (
	StateActive  = "active"
	StateNew     = "new"
	StateMissing = "missing"
)

// Setting keys and defaults.
const (
	SettingInterval = "global_interval_sec"
	SettingTimeout  = "global_timeout_sec"
	SettingRetries  = "global_retries"
	SettingAutoUp   = "global_auto_select_up"
	SettingAdmin    = "admin_user"
	SettingAdminPw  = "admin_hash"

	SettingAutoRefreshHours = "auto_refresh_hours"
	SettingAutoRefreshFrom  = "auto_refresh_from"
	SettingAutoRefreshTo    = "auto_refresh_to"
	SettingFastInterval     = "fast_interval_sec"
	SettingAutoUplink       = "auto_uplink"
)

// Roles of users and API tokens.
const (
	RoleAdmin  = "admin"  // may change everything
	RoleViewer = "viewer" // read-only
)

// User is a person who can log into the UI.
type User struct {
	ID        int64
	Name      string
	Hash      string // bcrypt
	Role      string
	CreatedAt time.Time
}

// APIToken grants access to the REST API. Only the SHA-256 of the token is stored.
type APIToken struct {
	ID        int64
	Name      string
	Hash      string
	Role      string
	CreatedBy string
	CreatedAt time.Time
	LastUsed  time.Time
	// Expires is when the token stops working; zero = never.
	Expires time.Time
}

// Expired reports whether the token can no longer be used.
func (t APIToken) Expired(now time.Time) bool { return !t.Expires.IsZero() && !now.Before(t.Expires) }

// Custom OID modes.
const (
	CustomScalar = "scalar" // one value, the OID is read as is
	CustomTable  = "table"  // a table column, one object per row
)

// CustomOID is an OID the user added on top of the built-in ones. It is
// found on Refresh like any other object and polled when selected.
type CustomOID struct {
	ID         int64
	Name       string // Prometheus metric name
	Help       string
	OID        string
	Mode       string // CustomScalar or CustomTable
	NameOID    string // table only: column with row names
	Counter    bool
	Scale      float64
	AutoSelect bool // select newly found objects
}

// Kind is the object kind of objects found for this OID.
func (c CustomOID) Kind() string { return "custom_" + strconv.FormatInt(c.ID, 10) }

// AuditRetention is how long audit log entries are kept.
const AuditRetention = 365 * 24 * time.Hour

// MinIntervalSec is the shortest poll interval allowed anywhere.
const MinIntervalSec = 5

// Credential holds SNMP access data. Secret fields are encrypted by the caller.
type Credential struct {
	ID          int64
	Name        string
	Version     string // "1", "2c" or "3"
	Community   string
	V3User      string
	V3Level     string // noAuthNoPriv, authNoPriv, authPriv
	V3AuthProto string // MD5, SHA, SHA224, SHA256, SHA384, SHA512
	V3AuthPass  string
	V3PrivProto string // DES, AES, AES192, AES256, AES192C, AES256C
	V3PrivPass  string
	V3Context   string
}

// PollProfile groups poll settings that many devices share.
type PollProfile struct {
	ID           int64
	Name         string
	IntervalSec  int
	TimeoutSec   int
	Retries      int
	AutoSelectUp bool
}

// Device is one SNMP agent.
type Device struct {
	ID           int64
	Name         string
	Address      string
	Port         int
	CredentialID int64
	ProfileID    int64 // 0 = use global settings
	IntervalSec  int   // 0 = inherit from profile/global
	Group        string
	Enabled      bool
	SysName      string
	SysDescr     string
	SysObjectID  string
	// Model, SWVersion and Serial come from ENTITY-MIB (chassis) or, when
	// the device lacks it, from sysDescr and sysObjectID.
	Model          string
	SWVersion      string
	Serial         string
	LastDiscovery  time.Time
	DiscoveryError string
	CreatedAt      time.Time
}

// Object is a discovered port or health item (CPU, memory, sensor...).
type Object struct {
	ID         int64
	DeviceID   int64
	Kind       string
	Key        string // stable identity across refreshes (ifName, sensor name)
	Idx        string // current SNMP index
	Name       string
	Descr      string
	Alias      string
	IfType     int
	SpeedMbps  int64
	OperStatus int
	Factor     float64
	Selected   bool
	State      string
	// Role is what the port is for (uplink, core, server, access or empty).
	// It is exported as the "role" label; uplinks can be polled faster.
	Role string
	// Neighbor is the device seen on the port by CDP or LLDP (its name as
	// it announces itself), NeighborPort its port and NeighborProto "cdp"
	// or "lldp". Discovery refreshes them; they are never set by hand.
	Neighbor      string
	NeighborPort  string
	NeighborProto string
}

// Settings are the global defaults.
type Settings struct {
	IntervalSec  int
	TimeoutSec   int
	Retries      int
	AutoSelectUp bool
	// AutoRefreshHours re-runs full discovery of every enabled device this
	// often (0 = off), only between hours AutoRefreshFrom and AutoRefreshTo
	// local time (equal values = any time).
	AutoRefreshHours int
	AutoRefreshFrom  int
	AutoRefreshTo    int
	// FastIntervalSec polls ports with the role "uplink" this often, in a
	// separate loop and scrape target (0 = with the rest of the device).
	FastIntervalSec int
	// AutoUplink gives new ports whose CDP/LLDP neighbour is another device
	// in Zirox the role uplink and ticks them (after the port rules).
	AutoUplink bool
}

// InRefreshWindow reports whether t falls into the scheduled refresh hours.
func (st Settings) InRefreshWindow(t time.Time) bool {
	h, from, to := t.Hour(), st.AutoRefreshFrom, st.AutoRefreshTo
	switch {
	case from == to:
		return true
	case from < to:
		return h >= from && h < to
	default: // window crosses midnight
		return h >= from || h < to
	}
}

// AuditEntry is one line of the change log.
type AuditEntry struct {
	ID      int64
	At      time.Time
	User    string
	Action  string
	Target  string
	Details string
}

// Store wraps the database.
type Store struct {
	db   *sql.DB
	path string
	// NewerSchema is set to the database's schema version when it was
	// written by a newer Zirox (after a rollback); 0 otherwise.
	NewerSchema int
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	s := &Store{db: db, path: path}
	if err := s.migrate(tables == 0); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := s.migrateAdmin(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate admin: %w", err)
	}
	return s, nil
}

// migrateAdmin moves the single admin account of older versions, kept in
// settings, into the users table.
func (s *Store) migrateAdmin() error {
	name, hash := s.GetSetting(SettingAdmin, ""), s.GetSetting(SettingAdminPw, "")
	if name == "" || hash == "" {
		return nil
	}
	if n, err := s.UserCount(); err != nil || n > 0 {
		return err
	}
	if err := s.SaveUser(&User{Name: name, Hash: hash, Role: RoleAdmin}); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM settings WHERE key IN (?,?)`, SettingAdmin, SettingAdminPw)
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// ---- settings ----

// GetSetting returns a raw setting value or def.
func (s *Store) GetSetting(key, def string) string {
	var v string
	if err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); err != nil {
		return def
	}
	return v
}

// SetSetting stores a raw setting value.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) intSetting(key string, def int) int {
	n, err := strconv.Atoi(s.GetSetting(key, ""))
	if err != nil {
		return def
	}
	return n
}

// Settings returns the global defaults.
func (s *Store) Settings() Settings {
	return Settings{
		IntervalSec:  max(s.intSetting(SettingInterval, 60), MinIntervalSec),
		TimeoutSec:   max(s.intSetting(SettingTimeout, 5), 1),
		Retries:      max(s.intSetting(SettingRetries, 1), 0),
		AutoSelectUp: s.GetSetting(SettingAutoUp, "1") == "1",

		AutoRefreshHours: max(s.intSetting(SettingAutoRefreshHours, 0), 0),
		AutoRefreshFrom:  hour(s.intSetting(SettingAutoRefreshFrom, 1)),
		AutoRefreshTo:    hour(s.intSetting(SettingAutoRefreshTo, 5)),
		FastIntervalSec:  fastInterval(s.intSetting(SettingFastInterval, DefaultFastIntervalSec)),
		AutoUplink:       s.GetSetting(SettingAutoUplink, "1") == "1",
	}
}

func hour(h int) int { return min(max(h, 0), 23) }

// DefaultFastIntervalSec is the default poll interval of uplink ports. Most
// Cisco platforms refresh interface counters every few seconds, so a shorter
// interval mostly shows jitter; 10 s still shows bursts a 60 s poll averages away.
const DefaultFastIntervalSec = 10

func fastInterval(n int) int {
	if n <= 0 {
		return 0
	}
	return max(n, MinIntervalSec)
}

// SetObjectRoles sets the role of objects of one device.
func (s *Store) SetObjectRoles(deviceID int64, roles map[int64]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id, r := range roles {
		if _, err := tx.Exec(`UPDATE objects SET role=? WHERE id=? AND device_id=?`, NormRole(r), id, deviceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveSettings stores the global defaults.
func (s *Store) SaveSettings(st Settings) error {
	auto, autoUp := "0", "0"
	if st.AutoSelectUp {
		auto = "1"
	}
	if st.AutoUplink {
		autoUp = "1"
	}
	for k, v := range map[string]string{
		SettingInterval: strconv.Itoa(max(st.IntervalSec, MinIntervalSec)),
		SettingTimeout:  strconv.Itoa(max(st.TimeoutSec, 1)),
		SettingRetries:  strconv.Itoa(max(st.Retries, 0)),
		SettingAutoUp:   auto,

		SettingAutoRefreshHours: strconv.Itoa(max(st.AutoRefreshHours, 0)),
		SettingAutoRefreshFrom:  strconv.Itoa(hour(st.AutoRefreshFrom)),
		SettingAutoRefreshTo:    strconv.Itoa(hour(st.AutoRefreshTo)),
		SettingFastInterval:     strconv.Itoa(fastInterval(st.FastIntervalSec)),
		SettingAutoUplink:       autoUp,
	} {
		if err := s.SetSetting(k, v); err != nil {
			return err
		}
	}
	return nil
}

// ---- credentials ----

const credCols = `id,name,version,community,v3_user,v3_level,v3_auth_proto,v3_auth_pass,v3_priv_proto,v3_priv_pass,v3_context`

func scanCred(sc interface{ Scan(...any) error }) (Credential, error) {
	var c Credential
	err := sc.Scan(&c.ID, &c.Name, &c.Version, &c.Community, &c.V3User, &c.V3Level, &c.V3AuthProto, &c.V3AuthPass, &c.V3PrivProto, &c.V3PrivPass, &c.V3Context)
	return c, err
}

// Credentials lists all credentials.
func (s *Store) Credentials() ([]Credential, error) {
	rows, err := s.db.Query(`SELECT ` + credCols + ` FROM credentials ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		c, err := scanCred(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Credential returns one credential.
func (s *Store) Credential(id int64) (Credential, error) {
	c, err := scanCred(s.db.QueryRow(`SELECT `+credCols+` FROM credentials WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// CredentialByName finds a credential by name.
func (s *Store) CredentialByName(name string) (Credential, error) {
	c, err := scanCred(s.db.QueryRow(`SELECT `+credCols+` FROM credentials WHERE name=?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// SaveCredential inserts (ID==0) or updates a credential.
func (s *Store) SaveCredential(c *Credential) error {
	if c.ID == 0 {
		res, err := s.db.Exec(`INSERT INTO credentials(name,version,community,v3_user,v3_level,v3_auth_proto,v3_auth_pass,v3_priv_proto,v3_priv_pass,v3_context) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			c.Name, c.Version, c.Community, c.V3User, c.V3Level, c.V3AuthProto, c.V3AuthPass, c.V3PrivProto, c.V3PrivPass, c.V3Context)
		if err != nil {
			return err
		}
		c.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.Exec(`UPDATE credentials SET name=?,version=?,community=?,v3_user=?,v3_level=?,v3_auth_proto=?,v3_auth_pass=?,v3_priv_proto=?,v3_priv_pass=?,v3_context=? WHERE id=?`,
		c.Name, c.Version, c.Community, c.V3User, c.V3Level, c.V3AuthProto, c.V3AuthPass, c.V3PrivProto, c.V3PrivPass, c.V3Context, c.ID)
	return err
}

// DeleteCredential removes a credential that no device uses.
func (s *Store) DeleteCredential(id int64) error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE credential_id=?`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("used by %d devices", n)
	}
	_, err := s.db.Exec(`DELETE FROM credentials WHERE id=?`, id)
	return err
}

// ---- poll profiles ----

// Profiles lists poll profiles.
func (s *Store) Profiles() ([]PollProfile, error) {
	rows, err := s.db.Query(`SELECT id,name,interval_sec,timeout_sec,retries,auto_select_up FROM poll_profiles ORDER BY interval_sec, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PollProfile
	for rows.Next() {
		var p PollProfile
		if err := rows.Scan(&p.ID, &p.Name, &p.IntervalSec, &p.TimeoutSec, &p.Retries, &p.AutoSelectUp); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Profile returns one poll profile.
func (s *Store) Profile(id int64) (PollProfile, error) {
	var p PollProfile
	err := s.db.QueryRow(`SELECT id,name,interval_sec,timeout_sec,retries,auto_select_up FROM poll_profiles WHERE id=?`, id).
		Scan(&p.ID, &p.Name, &p.IntervalSec, &p.TimeoutSec, &p.Retries, &p.AutoSelectUp)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// ProfileByName finds a profile by name.
func (s *Store) ProfileByName(name string) (PollProfile, error) {
	var id int64
	if err := s.db.QueryRow(`SELECT id FROM poll_profiles WHERE name=?`, name).Scan(&id); err != nil {
		return PollProfile{}, ErrNotFound
	}
	return s.Profile(id)
}

// SaveProfile inserts or updates a poll profile.
func (s *Store) SaveProfile(p *PollProfile) error {
	p.IntervalSec = max(p.IntervalSec, MinIntervalSec)
	p.TimeoutSec = max(p.TimeoutSec, 1)
	p.Retries = max(p.Retries, 0)
	if p.ID == 0 {
		res, err := s.db.Exec(`INSERT INTO poll_profiles(name,interval_sec,timeout_sec,retries,auto_select_up) VALUES(?,?,?,?,?)`,
			p.Name, p.IntervalSec, p.TimeoutSec, p.Retries, p.AutoSelectUp)
		if err != nil {
			return err
		}
		p.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.Exec(`UPDATE poll_profiles SET name=?,interval_sec=?,timeout_sec=?,retries=?,auto_select_up=? WHERE id=?`,
		p.Name, p.IntervalSec, p.TimeoutSec, p.Retries, p.AutoSelectUp, p.ID)
	return err
}

// DeleteProfile removes a profile; its devices fall back to global settings.
func (s *Store) DeleteProfile(id int64) error {
	_, err := s.db.Exec(`DELETE FROM poll_profiles WHERE id=?`, id)
	return err
}

// ---- custom OIDs ----

const customCols = `id,name,help,oid,mode,name_oid,counter,scale,auto_select`

func scanCustom(sc interface{ Scan(...any) error }) (CustomOID, error) {
	var c CustomOID
	err := sc.Scan(&c.ID, &c.Name, &c.Help, &c.OID, &c.Mode, &c.NameOID, &c.Counter, &c.Scale, &c.AutoSelect)
	return c, err
}

// CustomOIDs lists the user's OIDs.
func (s *Store) CustomOIDs() ([]CustomOID, error) {
	rows, err := s.db.Query(`SELECT ` + customCols + ` FROM custom_oids ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomOID
	for rows.Next() {
		c, err := scanCustom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CustomOID returns one custom OID.
func (s *Store) CustomOID(id int64) (CustomOID, error) {
	c, err := scanCustom(s.db.QueryRow(`SELECT `+customCols+` FROM custom_oids WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// SaveCustomOID inserts or updates a custom OID.
func (s *Store) SaveCustomOID(c *CustomOID) error {
	if c.Scale == 0 {
		c.Scale = 1
	}
	if c.ID == 0 {
		res, err := s.db.Exec(`INSERT INTO custom_oids(name,help,oid,mode,name_oid,counter,scale,auto_select) VALUES(?,?,?,?,?,?,?,?)`,
			c.Name, c.Help, c.OID, c.Mode, c.NameOID, c.Counter, c.Scale, c.AutoSelect)
		if err != nil {
			return err
		}
		c.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.Exec(`UPDATE custom_oids SET name=?,help=?,oid=?,mode=?,name_oid=?,counter=?,scale=?,auto_select=? WHERE id=?`,
		c.Name, c.Help, c.OID, c.Mode, c.NameOID, c.Counter, c.Scale, c.AutoSelect, c.ID)
	return err
}

// DeleteCustomOID removes a custom OID and the objects found for it.
func (s *Store) DeleteCustomOID(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM objects WHERE kind=?`, CustomOID{ID: id}.Kind()); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM custom_oids WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// CustomObjectCount returns how many devices have objects of a custom OID.
func (s *Store) CustomObjectCount(id int64) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(DISTINCT device_id) FROM objects WHERE kind=?`, CustomOID{ID: id}.Kind()).Scan(&n)
	return n
}

// EnsureDefaultProfiles creates the starter profiles on an empty database.
func (s *Store) EnsureDefaultProfiles() error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM poll_profiles`).Scan(&n); err != nil || n > 0 {
		return err
	}
	for _, p := range []PollProfile{
		{Name: "Fast (6 s)", IntervalSec: 6, TimeoutSec: 3, Retries: 0, AutoSelectUp: true},
		{Name: "Normal (60 s)", IntervalSec: 60, TimeoutSec: 5, Retries: 1, AutoSelectUp: true},
		{Name: "Slow (300 s)", IntervalSec: 300, TimeoutSec: 10, Retries: 2, AutoSelectUp: true},
	} {
		if err := s.SaveProfile(&p); err != nil {
			return err
		}
	}
	return nil
}

// ---- devices ----

const devCols = `id,name,address,port,credential_id,COALESCE(profile_id,0),interval_sec,group_name,enabled,sys_name,sys_descr,sys_object_id,last_discovery,discovery_error,created_at,model,sw_version,serial`

func scanDev(sc interface{ Scan(...any) error }) (Device, error) {
	var d Device
	var last, created int64
	err := sc.Scan(&d.ID, &d.Name, &d.Address, &d.Port, &d.CredentialID, &d.ProfileID, &d.IntervalSec, &d.Group, &d.Enabled,
		&d.SysName, &d.SysDescr, &d.SysObjectID, &last, &d.DiscoveryError, &created, &d.Model, &d.SWVersion, &d.Serial)
	if last > 0 {
		d.LastDiscovery = time.Unix(last, 0)
	}
	d.CreatedAt = time.Unix(created, 0)
	return d, err
}

// Devices lists all devices.
func (s *Store) Devices() ([]Device, error) {
	rows, err := s.db.Query(`SELECT ` + devCols + ` FROM devices ORDER BY group_name, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDev(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Device returns one device.
func (s *Store) Device(id int64) (Device, error) {
	d, err := scanDev(s.db.QueryRow(`SELECT `+devCols+` FROM devices WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// SaveDevice inserts or updates the editable fields of a device.
func (s *Store) SaveDevice(d *Device) error {
	if d.Port == 0 {
		d.Port = 161
	}
	if d.Port < 1 || d.Port > 65535 {
		return fmt.Errorf("port %d is not between 1 and 65535", d.Port)
	}
	if d.IntervalSec > 0 {
		d.IntervalSec = max(d.IntervalSec, MinIntervalSec)
	}
	if d.ID == 0 {
		d.CreatedAt = time.Now()
		res, err := s.db.Exec(`INSERT INTO devices(name,address,port,credential_id,profile_id,interval_sec,group_name,enabled,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			d.Name, d.Address, d.Port, d.CredentialID, nullID(d.ProfileID), d.IntervalSec, d.Group, d.Enabled, d.CreatedAt.Unix())
		if err != nil {
			return err
		}
		d.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.Exec(`UPDATE devices SET name=?,address=?,port=?,credential_id=?,profile_id=?,interval_sec=?,group_name=?,enabled=? WHERE id=?`,
		d.Name, d.Address, d.Port, d.CredentialID, nullID(d.ProfileID), d.IntervalSec, d.Group, d.Enabled, d.ID)
	return err
}

// SetDeviceEnabled toggles polling of a device.
func (s *Store) SetDeviceEnabled(id int64, on bool) error {
	_, err := s.db.Exec(`UPDATE devices SET enabled=? WHERE id=?`, on, id)
	return err
}

// DeleteDevice removes a device and its objects.
func (s *Store) DeleteDevice(id int64) error {
	_, err := s.db.Exec(`DELETE FROM devices WHERE id=?`, id)
	return err
}

// SetDiscoveryError records a failed discovery.
func (s *Store) SetDiscoveryError(id int64, msg string) error {
	_, err := s.db.Exec(`UPDATE devices SET discovery_error=? WHERE id=?`, msg, id)
	return err
}

// ---- objects ----

const objCols = `id,device_id,kind,key,idx,name,descr,alias,if_type,speed_mbps,oper_status,factor,selected,state,role,neighbor,neighbor_port,neighbor_proto`

// Objects returns all objects of a device ordered for display.
func (s *Store) Objects(deviceID int64) ([]Object, error) {
	rows, err := s.db.Query(`SELECT `+objCols+` FROM objects WHERE device_id=? ORDER BY kind<>'if', kind, CAST(idx AS INTEGER), idx`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Object
	for rows.Next() {
		var o Object
		if err := rows.Scan(&o.ID, &o.DeviceID, &o.Kind, &o.Key, &o.Idx, &o.Name, &o.Descr, &o.Alias, &o.IfType, &o.SpeedMbps, &o.OperStatus, &o.Factor, &o.Selected, &o.State, &o.Role, &o.Neighbor, &o.NeighborPort, &o.NeighborProto); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ApplyDiscovery replaces a device's objects with the merged result of a
// discovery and updates the device's system info, in one transaction.
func (s *Store) ApplyDiscovery(d Device, objs []Object) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE devices SET sys_name=?,sys_descr=?,sys_object_id=?,model=?,sw_version=?,serial=?,last_discovery=?,discovery_error='' WHERE id=?`,
		d.SysName, d.SysDescr, d.SysObjectID, d.Model, d.SWVersion, d.Serial, time.Now().Unix(), d.ID); err != nil {
		return err
	}
	// Known objects keep their row, so a device page opened before the
	// discovery still names the right ones when it is submitted.
	keep := map[int64]bool{}
	for _, o := range objs {
		keep[o.ID] = true
	}
	var gone []int64
	rows, err := tx.Query(`SELECT id FROM objects WHERE device_id=?`, d.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range gone {
		if _, err := tx.Exec(`DELETE FROM objects WHERE id=?`, id); err != nil {
			return err
		}
	}
	ins, err := tx.Prepare(`INSERT INTO objects(device_id,kind,key,idx,name,descr,alias,if_type,speed_mbps,oper_status,factor,selected,state,role,neighbor,neighbor_port,neighbor_proto) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	upd, err := tx.Prepare(`UPDATE objects SET idx=?,name=?,descr=?,alias=?,if_type=?,speed_mbps=?,oper_status=?,factor=?,selected=?,state=?,role=?,neighbor=?,neighbor_port=?,neighbor_proto=? WHERE id=? AND device_id=?`)
	if err != nil {
		return err
	}
	defer upd.Close()
	for _, o := range objs {
		if o.ID != 0 {
			_, err = upd.Exec(o.Idx, o.Name, o.Descr, o.Alias, o.IfType, o.SpeedMbps, o.OperStatus, o.Factor, o.Selected, o.State, o.Role, o.Neighbor, o.NeighborPort, o.NeighborProto, o.ID, d.ID)
		} else {
			_, err = ins.Exec(d.ID, o.Kind, o.Key, o.Idx, o.Name, o.Descr, o.Alias, o.IfType, o.SpeedMbps, o.OperStatus, o.Factor, o.Selected, o.State, o.Role, o.Neighbor, o.NeighborPort, o.NeighborProto)
		}
		if err != nil {
			return fmt.Errorf("save %s/%s: %w", o.Kind, o.Key, err)
		}
	}
	return tx.Commit()
}

// SaveSelection sets which objects are polled and marks new ones as seen.
func (s *Store) SaveSelection(deviceID int64, selected map[int64]bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE objects SET selected=0, state=CASE WHEN state='new' THEN 'active' ELSE state END WHERE device_id=?`, deviceID); err != nil {
		return err
	}
	for id, on := range selected {
		if !on {
			continue
		}
		if _, err := tx.Exec(`UPDATE objects SET selected=1 WHERE id=? AND device_id=?`, id, deviceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ObjectCounts returns, per device, the number of selected and total objects.
func (s *Store) ObjectCounts() (map[int64][2]int, error) {
	rows, err := s.db.Query(`SELECT device_id, SUM(selected AND state<>'missing'), COUNT(*) FROM objects GROUP BY device_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][2]int{}
	for rows.Next() {
		var id int64
		var sel, total int
		if err := rows.Scan(&id, &sel, &total); err != nil {
			return nil, err
		}
		out[id] = [2]int{sel, total}
	}
	return out, rows.Err()
}

// NewObjectCounts returns, per device, how many objects found by the last
// Refresh still wait to be looked at (state "new").
func (s *Store) NewObjectCounts() (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT device_id, COUNT(*) FROM objects WHERE state='new' GROUP BY device_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ObjectHit is an object found by a search, with its device.
type ObjectHit struct {
	Object
	DeviceName string
}

// SearchObjects finds ports and other objects by name, description or
// ifAlias (case-insensitive substring).
func (s *Store) SearchObjects(q string, limit int) ([]ObjectHit, error) {
	like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.ToLower(q)) + "%"
	rows, err := s.db.Query(`SELECT o.id,o.device_id,o.kind,o.key,o.idx,o.name,o.descr,o.alias,o.if_type,o.speed_mbps,o.oper_status,o.factor,o.selected,o.state,o.role,d.name
		FROM objects o JOIN devices d ON d.id=o.device_id
		WHERE lower(o.name) LIKE ? ESCAPE '\' OR lower(o.alias) LIKE ? ESCAPE '\' OR lower(o.descr) LIKE ? ESCAPE '\'
		ORDER BY d.name, o.kind, o.name LIMIT ?`, like, like, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ObjectHit
	for rows.Next() {
		var h ObjectHit
		o := &h.Object
		if err := rows.Scan(&o.ID, &o.DeviceID, &o.Kind, &o.Key, &o.Idx, &o.Name, &o.Descr, &o.Alias, &o.IfType, &o.SpeedMbps, &o.OperStatus, &o.Factor, &o.Selected, &o.State, &o.Role, &h.DeviceName); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ---- audit log ----

// AddAudit records who changed what, and drops entries older than AuditRetention.
func (s *Store) AddAudit(user, action, target, details string) error {
	now := time.Now()
	if _, err := s.db.Exec(`INSERT INTO audit_log(at,user,action,target,details) VALUES(?,?,?,?,?)`,
		now.UnixMilli(), user, action, target, details); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM audit_log WHERE at < ?`, now.Add(-AuditRetention).UnixMilli())
	return err
}

// AuditLog returns the newest entries first. A non-empty query filters by
// user, action, target or details.
func (s *Store) AuditLog(query string, limit int) ([]AuditEntry, error) {
	q := `SELECT id,at,user,action,target,details FROM audit_log`
	var args []any
	if query != "" {
		like := "%" + query + "%"
		q += ` WHERE user LIKE ? OR action LIKE ? OR target LIKE ? OR details LIKE ?`
		args = append(args, like, like, like, like)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.User, &e.Action, &e.Target, &e.Details); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- users ----

const userCols = `id,name,pw_hash,role,created_at`

func scanUser(sc interface{ Scan(...any) error }) (User, error) {
	var u User
	var at int64
	err := sc.Scan(&u.ID, &u.Name, &u.Hash, &u.Role, &at)
	u.CreatedAt = time.Unix(at, 0)
	return u, err
}

// UserCount returns the number of users.
func (s *Store) UserCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// AdminCount returns the number of users with the admin role.
func (s *Store) AdminCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE role=?`, RoleAdmin).Scan(&n)
	return n, err
}

// Users lists all users by name.
func (s *Store) Users() ([]User, error) {
	rows, err := s.db.Query(`SELECT ` + userCols + ` FROM users ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// User returns a user by id.
func (s *Store) User(id int64) (User, error) {
	u, err := scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// UserByName returns a user by login name.
func (s *Store) UserByName(name string) (User, error) {
	u, err := scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE name=?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// SaveUser inserts or updates a user.
func (s *Store) SaveUser(u *User) error {
	if u.Role != RoleAdmin && u.Role != RoleViewer {
		return fmt.Errorf("unknown role %q", u.Role)
	}
	if u.ID == 0 {
		u.CreatedAt = time.Now()
		res, err := s.db.Exec(`INSERT INTO users(name,pw_hash,role,created_at) VALUES(?,?,?,?)`, u.Name, u.Hash, u.Role, u.CreatedAt.Unix())
		if err != nil {
			return err
		}
		u.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.Exec(`UPDATE users SET name=?, pw_hash=?, role=? WHERE id=?`, u.Name, u.Hash, u.Role, u.ID)
	return err
}

// DeleteUser removes a user.
func (s *Store) DeleteUser(id int64) error {
	_, err := s.db.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

// ---- API tokens ----

const tokenCols = `id,name,hash,role,created_by,created_at,last_used,expires_at`

func scanToken(sc interface{ Scan(...any) error }) (APIToken, error) {
	var t APIToken
	var at, used, exp int64
	err := sc.Scan(&t.ID, &t.Name, &t.Hash, &t.Role, &t.CreatedBy, &at, &used, &exp)
	t.CreatedAt = time.Unix(at, 0)
	if exp > 0 {
		t.Expires = time.Unix(exp, 0)
	}
	if used > 0 {
		t.LastUsed = time.Unix(used, 0)
	}
	return t, err
}

// APITokens lists all tokens by name.
func (s *Store) APITokens() ([]APIToken, error) {
	rows, err := s.db.Query(`SELECT ` + tokenCols + ` FROM api_tokens ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// APITokenByHash finds a token by the SHA-256 of its value.
func (s *Store) APITokenByHash(hash string) (APIToken, error) {
	t, err := scanToken(s.db.QueryRow(`SELECT `+tokenCols+` FROM api_tokens WHERE hash=?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// CreateAPIToken stores a new token.
func (s *Store) CreateAPIToken(t *APIToken) error {
	if t.Role != RoleAdmin && t.Role != RoleViewer {
		return fmt.Errorf("unknown role %q", t.Role)
	}
	t.CreatedAt = time.Now()
	var exp int64
	if !t.Expires.IsZero() {
		exp = t.Expires.Unix()
	}
	res, err := s.db.Exec(`INSERT INTO api_tokens(name,hash,role,created_by,created_at,expires_at) VALUES(?,?,?,?,?,?)`,
		t.Name, t.Hash, t.Role, t.CreatedBy, t.CreatedAt.Unix(), exp)
	if err != nil {
		return err
	}
	t.ID, err = res.LastInsertId()
	return err
}

// SetAPITokenExpiry changes when a token stops working (zero = never).
func (s *Store) SetAPITokenExpiry(id int64, at time.Time) error {
	var exp int64
	if !at.IsZero() {
		exp = at.Unix()
	}
	_, err := s.db.Exec(`UPDATE api_tokens SET expires_at=? WHERE id=?`, exp, id)
	return err
}

// TouchAPIToken records that a token was used, at most once a minute.
func (s *Store) TouchAPIToken(id int64) {
	now := time.Now().Unix()
	_, _ = s.db.Exec(`UPDATE api_tokens SET last_used=? WHERE id=? AND last_used < ?`, now, id, now-60)
}

// APIToken returns a token by id.
func (s *Store) APIToken(id int64) (APIToken, error) {
	t, err := scanToken(s.db.QueryRow(`SELECT `+tokenCols+` FROM api_tokens WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// DeleteAPIToken revokes a token.
func (s *Store) DeleteAPIToken(id int64) error {
	_, err := s.db.Exec(`DELETE FROM api_tokens WHERE id=?`, id)
	return err
}
