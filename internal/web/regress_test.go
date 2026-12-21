package web_test

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Boor0n/zirox-snmp-exporter/internal/snmpx/snmptest"
	"github.com/Boor0n/zirox-snmp-exporter/internal/store"
)

func (e *env) loginAndAdd(addr string) {
	e.t.Helper()
	e.post("/login", url.Values{"user": {"admin"}, "password": {"password123"}})
	e.post("/devices/new", url.Values{"address": {addr}, "name": {"sw1"}, "port": {"161"}, "enabled": {"on"},
		"credential_id": {"new"}, "cred_name": {"ro"}, "version": {"2c"}, "community": {"public"}, "profile_id": {"0"}})
	e.waitDiscovery(1)
}

func (e *env) ticked() map[string]bool {
	m := map[string]bool{}
	objs, _ := e.st.Objects(1)
	for _, o := range objs {
		m[o.Key] = o.Selected
	}
	return m
}

// A device page left open during a Refresh must not lose ticks when it is
// submitted: neither of the ports it shows nor of the ones found since.
func TestApplyFromPageOlderThanRefresh(t *testing.T) {
	e := setup(t)
	a := snmptest.Switch(4)
	e.setAgent("10.0.0.1", a)
	e.loginAndAdd("10.0.0.1")

	_, page := e.get("/devices/1")
	shown := regexp.MustCompile(`name="shown" value="([^"]+)"`).FindStringSubmatch(page)
	if shown == nil {
		t.Fatal("the page does not list its objects")
	}
	form := url.Values{"shown": {shown[1]}}
	for _, m := range regexp.MustCompile(`name="obj" value="(\d+)"[^>]*\schecked`).FindAllStringSubmatch(page, -1) {
		form.Add("obj", m[1])
	}
	before := e.ticked()

	snmptest.AddPort(a, 5, "Ethernet1/5", 6, true)
	e.post("/devices/1/refresh", nil)
	e.waitDiscovery(1)
	e.post("/devices/1/selection", form)

	after := e.ticked()
	for k, on := range before {
		if after[k] != on {
			t.Errorf("%s: ticked = %v, was %v", k, after[k], on)
		}
	}
	if !after["Ethernet1/5"] {
		t.Error("the port found after the page was opened lost its tick")
	}
}

func TestImportCustomOIDsAndCompleteTicks(t *testing.T) {
	e := setup(t)
	a := snmptest.Switch(4)
	a.Set("1.3.6.1.4.1.99999.1.0", 7)
	e.setAgent("10.0.0.1", a)
	e.post("/login", url.Values{"user": {"admin"}, "password": {"password123"}})
	const conf = `zirox_config: 1
credentials:
  - {name: ro, version: 2c, community: public}
custom_oids:
  - {name: my_value, oid: %s, mode: scalar, auto_select: true}
devices:
  - name: sw1
    address: 10.0.0.1
    credential: ro
    polled: ["if:Ethernet1/1", "custom:my_value:my_value"]
`
	if _, page := e.post("/config/import", url.Values{"yaml": {fmt.Sprintf(conf, "not-an-oid")}, "action": {"apply"}}); !strings.Contains(page, "is not a numeric OID") {
		t.Errorf("a bad OID was accepted: %s", flash(page))
	}
	if _, page := e.post("/config/import", url.Values{"yaml": {fmt.Sprintf(conf, "1.3.6.1.4.1.99999.1.0")}, "action": {"apply"}}); !strings.Contains(page, "Imported:") {
		t.Fatalf("import: %s", flash(page))
	}
	e.waitDiscovery(1)
	for k, on := range e.ticked() {
		if want := k == "Ethernet1/1" || k == "my_value"; on != want {
			t.Errorf("%s: ticked = %v, want %v", k, on, want)
		}
	}
	e.waitPoll(1, time.Time{})
	if _, m := e.get("/probe?target=1"); !strings.Contains(m, "my_value 7") {
		t.Error("the imported OID is not polled without a restart")
	}
}

func TestLoginStaysOnThisSite(t *testing.T) {
	e := setup(t)
	e.c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for next, want := range map[string]string{`/\evil.example`: "/", "//evil.example": "/", "https://evil.example": "/", "/devices?q=a": "/devices?q=a"} {
		r, err := e.c.PostForm(e.srv.URL+"/login", url.Values{"user": {"admin"}, "password": {"password123"}, "next": {next}})
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if got := r.Header.Get("Location"); got != want {
			t.Errorf("next %q leads to %q, want %q", next, got, want)
		}
	}
}

func TestBadPortIsRejected(t *testing.T) {
	e := setup(t)
	c := store.Credential{Name: "c", Version: "2c"}
	if err := e.st.SaveCredential(&c); err != nil {
		t.Fatal(err)
	}
	for _, p := range []int{-1, 70000} {
		if err := e.st.SaveDevice(&store.Device{Name: "x", Address: "10.0.0.1", Port: p, CredentialID: c.ID}); err == nil {
			t.Errorf("port %d accepted", p)
		}
	}
}

// Descriptions typed in CP1251 are not UTF-8; the port must still be exported.
func TestNonUTF8Description(t *testing.T) {
	e := setup(t)
	a := snmptest.Switch(1)
	a.Set("1.3.6.1.2.1.31.1.1.1.18.1", []byte("\xca\xe0\xed\xe0\xeb to core"))
	e.setAgent("10.0.0.1", a)
	e.loginAndAdd("10.0.0.1")
	e.waitPoll(1, time.Time{})
	_, m := e.get("/probe?target=1")
	if !regexp.MustCompile(`ifHCInOctets\{[^}]*to core"[^}]*ifName="Ethernet1/1"`).MatchString(m) {
		t.Errorf("no traffic series for a port with a CP1251 description:\n%.600s", m)
	}
}
