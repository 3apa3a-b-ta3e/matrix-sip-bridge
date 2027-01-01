package main

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/rs/zerolog"
)

// SIP over TLS (docs/REGISTRATION.md, "TLS"): the PBX's certificate is checked against the host
// name the account names (or its address, if that is what it names), with the system's CAs and
// those in sip.tls_ca. A TLS account's requests go to its host name, not to the address the
// bridge checked against servers_allowed: a name pointed elsewhere later fails the certificate
// check, unless sip.tls_insecure turns that off (then they go to the checked address).
func sipTLSConfig(caFile string, insecure bool) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: insecure}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("sip.tls_ca: %w", err)
		}
		if c.RootCAs, err = x509.SystemCertPool(); err != nil || c.RootCAs == nil {
			c.RootCAs = x509.NewCertPool()
		}
		if !c.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("sip.tls_ca: no certificates in %s", caFile)
		}
	}
	return c, nil
}

// tlsReport logs what each server negotiates, once for every combination: whether anything still
// needs P-256 or has no post-quantum key exchange (docs/REGISTRATION.md, "TLS"). It refuses nothing.
func tlsReport(log zerolog.Logger) func(tls.ConnectionState) error {
	var seen sync.Map
	return func(cs tls.ConnectionState) error {
		version, exchange, certs := tls.VersionName(cs.Version), cs.CurveID.String(), certKeys(cs.PeerCertificates)
		if cs.CurveID == 0 { // TLS 1.2 agrees on it only after the certificate
			exchange = "unknown"
		}
		if _, old := seen.LoadOrStore(strings.Join([]string{cs.ServerName, version, exchange, certs}, "|"), true); !old {
			log.Info().Str("server", cs.ServerName).Str("tls", version).Str("key_exchange", exchange).
				Bool("post_quantum", postQuantum(cs.CurveID)).Str("certificate_keys", certs).Msg("TLS connection")
		}
		return nil
	}
}

func postQuantum(c tls.CurveID) bool {
	switch c {
	case tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024, tls.MLKEM1024:
		return true
	}
	return false
}

// certKeys names the keys of a certificate chain, the server's own first.
func certKeys(chain []*x509.Certificate) string {
	var keys []string
	for _, c := range chain {
		switch k := c.PublicKey.(type) {
		case *ecdsa.PublicKey:
			keys = append(keys, k.Curve.Params().Name)
		case *rsa.PublicKey:
			keys = append(keys, fmt.Sprintf("RSA-%d", k.N.BitLen()))
		default:
			keys = append(keys, c.PublicKeyAlgorithm.String())
		}
	}
	return strings.Join(keys, ", ")
}
