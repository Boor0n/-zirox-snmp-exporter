package snmpx

import (
	"slices"
	"testing"

	"github.com/gosnmp/gosnmp"
)

// fakeAgent answers GETs like a picky device: requests of more than maxVarbinds
// OIDs get tooBig, and any OID in bad gets the status bad (with its index).
type fakeAgent struct {
	maxVarbinds int
	bad         map[string]gosnmp.SNMPError
	noIndex     bool // error answers carry no error-index
	requests    int
}

func (a *fakeAgent) get(oids []string) (*gosnmp.SnmpPacket, error) {
	a.requests++
	if a.maxVarbinds > 0 && len(oids) > a.maxVarbinds {
		return &gosnmp.SnmpPacket{Error: gosnmp.TooBig}, nil
	}
	pkt := &gosnmp.SnmpPacket{}
	for i, o := range oids {
		if st, ok := a.bad[o]; ok {
			pkt.Error = st
			if !a.noIndex {
				pkt.ErrorIndex = uint8(i + 1)
			}
			pkt.Variables = nil
			return pkt, nil
		}
		pkt.Variables = append(pkt.Variables, gosnmp.SnmpPDU{Name: "." + o, Type: gosnmp.Counter64, Value: uint64(i)})
	}
	return pkt, nil
}

func oidList(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "1.3.6.1.2.1.31.1.1.1.6." + string(rune('a'+i))
	}
	return out
}

func names(pdus []gosnmp.SnmpPDU) []string {
	var out []string
	for _, p := range pdus {
		out = append(out, trimOID(p.Name))
	}
	slices.Sort(out)
	return out
}

func TestGetRecover(t *testing.T) {
	oids := oidList(20)
	tests := []struct {
		name   string
		agent  fakeAgent
		want   []string // OIDs expected back
		status gosnmp.SNMPError
		maxReq int
	}{
		{name: "clean", agent: fakeAgent{}, want: oids, maxReq: 1},
		{name: "tooBig splits", agent: fakeAgent{maxVarbinds: 6}, want: oids, status: gosnmp.TooBig, maxReq: 9},
		{name: "genErr with index drops one OID", agent: fakeAgent{bad: map[string]gosnmp.SNMPError{oids[3]: gosnmp.GenErr}},
			want: append(slices.Clone(oids[:3]), oids[4:]...), status: gosnmp.GenErr, maxReq: 2},
		{name: "genErr without index bisects", agent: fakeAgent{noIndex: true, bad: map[string]gosnmp.SNMPError{oids[17]: gosnmp.GenErr}},
			want: append(slices.Clone(oids[:17]), oids[18:]...), status: gosnmp.GenErr, maxReq: 12},
		{name: "authorizationError is request-wide", agent: fakeAgent{bad: map[string]gosnmp.SNMPError{oids[0]: gosnmp.AuthorizationError}},
			want: nil, status: gosnmp.AuthorizationError, maxReq: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			budget := max(maxRecoveryRequests, len(oids))
			pdus, st, err := getRecover(tc.agent.get, oids, &budget)
			if err != nil {
				t.Fatal(err)
			}
			want := slices.Clone(tc.want)
			slices.Sort(want)
			if got := names(pdus); !slices.Equal(got, want) {
				t.Errorf("got %d OIDs %v, want %d", len(got), got, len(want))
			}
			if st != tc.status {
				t.Errorf("status %v, want %v", st, tc.status)
			}
			if tc.agent.requests > tc.maxReq {
				t.Errorf("%d requests, want at most %d", tc.agent.requests, tc.maxReq)
			}
		})
	}
}

func TestGetRecoverBudget(t *testing.T) {
	// Every OID is bad: the number of requests stays within the budget.
	oids := oidList(20)
	a := fakeAgent{bad: map[string]gosnmp.SNMPError{}}
	for _, o := range oids {
		a.bad[o] = gosnmp.GenErr
	}
	budget := 5
	pdus, st, err := getRecover(a.get, oids, &budget)
	if err != nil || len(pdus) != 0 || st != gosnmp.GenErr {
		t.Fatalf("pdus %d status %v err %v", len(pdus), st, err)
	}
	if a.requests > 6 {
		t.Fatalf("%d requests, budget allowed 6", a.requests)
	}
}
