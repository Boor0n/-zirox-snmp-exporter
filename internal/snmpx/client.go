// Package snmpx talks SNMP to devices: discovery walks and lightweight polls.
package snmpx

import (
	"fmt"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/Boor0n/zirox-snmp-exporter/internal/store"
)

// maxOidsPerGet caps the varbinds sent in one GET request. 40 fits three
// ports (counters plus ifName/ifAlias checks) in one packet of about 1.3 KB.
const maxOidsPerGet = 40

// Session is the subset of SNMP operations the app needs. Tests use a fake.
type Session interface {
	Walk(root string) ([]gosnmp.SnmpPDU, error)
	Get(oids []string) ([]gosnmp.SnmpPDU, error)
	Version() string
	Close()
}

// Target describes how to reach one device. Credential secrets are plain text.
type Target struct {
	Address string
	Port    int
	Cred    store.Credential
	Timeout time.Duration
	Retries int
}

// Dialer opens sessions. The default dials real devices with gosnmp.
type Dialer func(t Target) (Session, error)

// Dial connects to a device over UDP.
func Dial(t Target) (Session, error) {
	g := &gosnmp.GoSNMP{
		Target:         t.Address,
		Port:           uint16(t.Port),
		Transport:      "udp",
		Timeout:        t.Timeout,
		Retries:        t.Retries,
		MaxOids:        maxOidsPerGet,
		MaxRepetitions: 25,
	}
	if g.Port == 0 {
		g.Port = 161
	}
	switch t.Cred.Version {
	case "1":
		g.Version = gosnmp.Version1
		g.Community = t.Cred.Community
	case "2c", "":
		g.Version = gosnmp.Version2c
		g.Community = t.Cred.Community
	case "3":
		g.Version = gosnmp.Version3
		g.SecurityModel = gosnmp.UserSecurityModel
		g.ContextName = t.Cred.V3Context
		usm := &gosnmp.UsmSecurityParameters{UserName: t.Cred.V3User}
		switch t.Cred.V3Level {
		case "authPriv":
			g.MsgFlags = gosnmp.AuthPriv
		case "authNoPriv":
			g.MsgFlags = gosnmp.AuthNoPriv
		default:
			g.MsgFlags = gosnmp.NoAuthNoPriv
		}
		if g.MsgFlags != gosnmp.NoAuthNoPriv {
			ap, err := authProto(t.Cred.V3AuthProto)
			if err != nil {
				return nil, err
			}
			usm.AuthenticationProtocol = ap
			usm.AuthenticationPassphrase = t.Cred.V3AuthPass
		}
		if g.MsgFlags == gosnmp.AuthPriv {
			pp, err := privProto(t.Cred.V3PrivProto)
			if err != nil {
				return nil, err
			}
			usm.PrivacyProtocol = pp
			usm.PrivacyPassphrase = t.Cred.V3PrivPass
		}
		g.SecurityParameters = usm
	default:
		return nil, fmt.Errorf("unknown SNMP version %q", t.Cred.Version)
	}
	if err := g.Connect(); err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return &session{g: g, version: t.Cred.Version}, nil
}

func authProto(s string) (gosnmp.SnmpV3AuthProtocol, error) {
	switch strings.ToUpper(s) {
	case "MD5":
		return gosnmp.MD5, nil
	case "SHA", "SHA1", "":
		return gosnmp.SHA, nil
	case "SHA224":
		return gosnmp.SHA224, nil
	case "SHA256":
		return gosnmp.SHA256, nil
	case "SHA384":
		return gosnmp.SHA384, nil
	case "SHA512":
		return gosnmp.SHA512, nil
	}
	return 0, fmt.Errorf("unknown auth protocol %q", s)
}

func privProto(s string) (gosnmp.SnmpV3PrivProtocol, error) {
	switch strings.ToUpper(s) {
	case "DES":
		return gosnmp.DES, nil
	case "AES", "AES128", "":
		return gosnmp.AES, nil
	case "AES192":
		return gosnmp.AES192, nil
	case "AES256":
		return gosnmp.AES256, nil
	case "AES192C":
		return gosnmp.AES192C, nil
	case "AES256C":
		return gosnmp.AES256C, nil
	}
	return 0, fmt.Errorf("unknown privacy protocol %q", s)
}

type session struct {
	g       *gosnmp.GoSNMP
	version string
}

func (s *session) Version() string { return s.version }

func (s *session) Close() {
	if s.g.Conn != nil {
		s.g.Conn.Close()
	}
}

func (s *session) Walk(root string) ([]gosnmp.SnmpPDU, error) {
	if s.g.Version == gosnmp.Version1 {
		return s.g.WalkAll(root)
	}
	return s.g.BulkWalkAll(root)
}

// Get fetches oids in chunks. Missing instances are dropped from the result.
// When nothing came back and the device answered with an error status
// (such as authorizationError), that status is returned as *StatusError.
func (s *session) Get(oids []string) ([]gosnmp.SnmpPDU, error) {
	var out []gosnmp.SnmpPDU
	status := gosnmp.NoError
	for start := 0; start < len(oids); start += maxOidsPerGet {
		chunk := oids[start:min(start+maxOidsPerGet, len(oids))]
		budget := max(maxRecoveryRequests, len(chunk))
		pdus, st, err := getRecover(s.g.Get, chunk, &budget)
		out = append(out, pdus...)
		if err != nil {
			return out, err
		}
		if st != gosnmp.NoError && st != gosnmp.NoSuchName && status == gosnmp.NoError {
			status = st
		}
	}
	if len(out) == 0 && status != gosnmp.NoError {
		return nil, &StatusError{Status: status}
	}
	return out, nil
}

// maxRecoveryRequests is the least number of extra requests one chunk may
// cost when the device rejects it (at most one per OID otherwise, as SNMPv1
// needs to skip unknown OIDs), so a broken agent cannot flood itself.
const maxRecoveryRequests = 12

// getRecover sends one GET and works around error answers that would
// otherwise lose every value of the request:
//   - tooBig (the answer does not fit the agent's packet size, common on
//     Cisco with long port descriptions): the request is split in halves;
//   - an error naming one varbind (noSuchName in SNMPv1, genErr from a
//     sensor that cannot be read, ...): that OID is dropped and the rest
//     asked again;
//   - an error naming no varbind: halves again, to isolate the bad OID.
//
// Request-wide errors such as authorizationError are returned as they are.
// It returns the values it got and the first error status seen.
func getRecover(get func([]string) (*gosnmp.SnmpPacket, error), oids []string, budget *int) ([]gosnmp.SnmpPDU, gosnmp.SNMPError, error) {
	pkt, err := get(oids)
	if err != nil {
		return nil, gosnmp.NoError, err
	}
	if pkt.Error == gosnmp.NoError {
		return valid(pkt.Variables), gosnmp.NoError, nil
	}
	if len(oids) == 1 || !perVarbind(pkt.Error) || *budget <= 0 {
		return nil, pkt.Error, nil
	}
	var parts [][]string
	if i := int(pkt.ErrorIndex); pkt.Error != gosnmp.TooBig && i >= 1 && i <= len(oids) {
		rest := append(append([]string{}, oids[:i-1]...), oids[i:]...)
		parts = [][]string{rest}
	} else {
		h := len(oids) / 2
		parts = [][]string{oids[:h], oids[h:]}
	}
	var out []gosnmp.SnmpPDU
	status := pkt.Error
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		if *budget <= 0 {
			break
		}
		*budget--
		pdus, _, err := getRecover(get, part, budget)
		if err != nil {
			return out, status, err
		}
		out = append(out, pdus...)
	}
	return out, status, nil
}

// perVarbind reports whether an error status may come from one bad OID of
// the request rather than from the request as a whole.
func perVarbind(e gosnmp.SNMPError) bool {
	switch e {
	case gosnmp.TooBig, gosnmp.NoSuchName, gosnmp.BadValue, gosnmp.GenErr, gosnmp.NoAccess:
		return true
	}
	return false
}

func valid(pdus []gosnmp.SnmpPDU) []gosnmp.SnmpPDU {
	out := pdus[:0:0]
	for _, p := range pdus {
		switch p.Type {
		case gosnmp.NoSuchObject, gosnmp.NoSuchInstance, gosnmp.EndOfMibView, gosnmp.Null:
			continue
		}
		out = append(out, p)
	}
	return out
}
