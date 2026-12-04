// tlscheck probes hosts against the PicoPaaS TLS policy (docs/ARCHITECTURE.md "TLS policy"). Needs Go >= 1.25
// (crypto/tls ConnectionState.CurveID; ML-KEM hybrid groups on by default). Run: go run scripts/tlscheck/main.go HOST[:PORT]...
//
// Fails (exit 1) if, for any host:
//   - a TLS 1.0 or 1.1 handshake succeeds,
//   - a TLS 1.2 handshake succeeds with any cipher suite outside the allowed AEAD ECDHE list (CBC, RSA key exchange, ...),
//   - none of the allowed TLS 1.2 suites is accepted (probe sanity),
//   - TLS 1.3 does not negotiate X25519MLKEM768.
//
// Certificate verification is on (a bad cert is a finding too); only the suite/version/group is under test.
package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

var allowed = map[uint16]bool{
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256:         true,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384:         true,
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256:   true,
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256:       true,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384:       true,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256: true,
}

func dial(addr, name string, cfg *tls.Config) (*tls.ConnectionState, error) {
	cfg.ServerName = name
	cfg.InsecureSkipVerify = os.Getenv("TLSCHECK_INSECURE") == "1" //nolint:gosec // local proof only, never set in CI
	d := &net.Dialer{Timeout: 10 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", addr, cfg)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	st := c.ConnectionState()
	return &st, nil
}

func check(target string) (failures int) {
	// Local testing only: "SNI-NAME@ADDR:PORT" dials ADDR with that SNI; TLSCHECK_INSECURE=1 skips cert verification.
	host, addr, found := strings.Cut(target, "@")
	if !found {
		h, port, err := net.SplitHostPort(target)
		if err != nil {
			h, port = target, "443"
		}
		host, addr = h, net.JoinHostPort(h, port)
	}
	fail := func(f string, a ...any) { failures++; fmt.Printf("FAIL %s: "+f+"\n", append([]any{host}, a...)...) }

	for _, v := range []struct {
		name string
		ver  uint16
	}{{"TLS1.0", tls.VersionTLS10}, {"TLS1.1", tls.VersionTLS11}} {
		if _, err := dial(addr, host, &tls.Config{MinVersion: v.ver, MaxVersion: v.ver}); err == nil {
			fail("%s handshake succeeded", v.name)
		} else {
			fmt.Printf("ok   %s: %s rejected (%v)\n", host, v.name, err)
		}
	}

	// Every TLS 1.2 suite Go knows (secure and insecure lists), one handshake each.
	var suites []*tls.CipherSuite
	suites = append(suites, tls.CipherSuites()...)
	suites = append(suites, tls.InsecureCipherSuites()...)
	accepted := 0
	for _, s := range suites {
		if !hasVersion(s, tls.VersionTLS12) {
			continue
		}
		st, err := dial(addr, host, &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{s.ID}})
		if err != nil {
			continue
		}
		if st.CipherSuite != s.ID {
			continue
		}
		if allowed[s.ID] {
			accepted++
			fmt.Printf("ok   %s: TLS1.2 %s accepted\n", host, s.Name)
		} else {
			fail("TLS1.2 %s accepted (not an allowed AEAD ECDHE suite)", s.Name)
		}
	}
	if accepted == 0 {
		fail("no allowed TLS1.2 suite was accepted (probe or server broken)")
	}

	st, err := dial(addr, host, &tls.Config{MinVersion: tls.VersionTLS13})
	switch {
	case err != nil:
		fail("TLS1.3 handshake failed: %v", err)
	case st.CurveID != tls.X25519MLKEM768:
		fail("TLS1.3 negotiated group %v, want X25519MLKEM768", st.CurveID)
	default:
		fmt.Printf("ok   %s: TLS1.3 group %v\n", host, st.CurveID)
	}
	return failures
}

func hasVersion(s *tls.CipherSuite, v uint16) bool {
	for _, x := range s.SupportedVersions {
		if x == v {
			return true
		}
	}
	return false
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: tlscheck HOST[:PORT]...")
		os.Exit(2)
	}
	total := 0
	for _, t := range os.Args[1:] {
		total += check(t)
	}
	if total > 0 {
		fmt.Printf("%d policy violation(s)\n", total)
		os.Exit(1)
	}
	fmt.Println("TLS policy OK")
}
