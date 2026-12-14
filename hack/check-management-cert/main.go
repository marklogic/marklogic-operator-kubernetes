// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

// Command check-management-cert verifies a named server certificate offline.
// It does not require a private key, kubeconfig, or network access.
package main

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: check-management-cert POD_FQDN cacert.pem tls.crt")
		os.Exit(2)
	}
	ca, err := os.ReadFile(os.Args[2])
	if err == nil {
		var chain []byte
		chain, err = os.ReadFile(os.Args[3])
		if err == nil {
			err = verify(os.Args[1], ca, chain)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Verified named server certificate for", os.Args[1])
}

func verify(host string, ca, chain []byte) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("no valid CA in cacert.pem")
	}
	block, rest := pem.Decode(chain)
	if block == nil || block.Type != "CERTIFICATE" {
		return fmt.Errorf("expected server certificate first in tls.crt")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	// The Pod selects a file by CN. The management client checks the SAN.
	if host == "" || host != leaf.Subject.CommonName {
		return fmt.Errorf("certificate CN %q does not match Pod FQDN %q", leaf.Subject.CommonName, host)
	}
	intermediates := x509.NewCertPool()
	intermediates.AppendCertsFromPEM(rest)
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: host}); err != nil {
		return fmt.Errorf("check CA chain and DNS SAN for %s: %w", host, err)
	}
	return nil
}
