package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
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
