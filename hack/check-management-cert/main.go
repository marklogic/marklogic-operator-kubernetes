// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

// Command check-management-cert verifies a named server certificate offline.
// It does not require a private key, kubeconfig, or network access.
package main

import (
	"bytes"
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
	fmt.Println("Verified named server certificate, DNS SAN and CA bundle for", os.Args[1])
}

func verify(host string, ca, chain []byte) error {
	block, _ := pem.Decode(chain)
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
	// copy-certs.sh compares the RSA modulus and runs openssl verify
	// -CAfile without -partial_chain or -untrusted. Only cacert.pem can
	// supply the intermediates, and the chain must reach a root.
	if leaf.PublicKeyAlgorithm != x509.RSA {
		return fmt.Errorf("copy-certs requires an RSA named server certificate, found %s", leaf.PublicKeyAlgorithm)
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	hasRoot := false
	for len(ca) > 0 {
		block, rest := pem.Decode(ca)
		if block == nil {
			break
		}
		ca = rest
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("invalid certificate in cacert.pem: %w", err)
		}
		if bytes.Equal(cert.RawSubject, cert.RawIssuer) && cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil {
			roots.AddCert(cert)
			hasRoot = true
		} else {
			intermediates.AddCert(cert)
		}
	}
	if !hasRoot {
		return fmt.Errorf("include the self-signed root CA in cacert.pem")
	}
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: host}); err != nil {
		return fmt.Errorf("check the root and all issuing intermediates in cacert.pem and DNS SAN for %s: %w", host, err)
	}
	return nil
}
