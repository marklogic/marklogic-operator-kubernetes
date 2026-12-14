// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

func TestNamedCertificatePreflight(t *testing.T) {
	const host = "dnode-0.dnode.ns.svc.cluster.local"
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	issue := func(cert *x509.Certificate) []byte {
		der, err := x509.CreateCertificate(rand.Reader, cert, &template, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	ca := issue(&template)
	for _, tc := range []struct {
		name, cn string
		sans     []string
		pass     bool
	}{
		{"valid", host, []string{host}, true},
		{"CN only", host, nil, false},
		{"wrong SAN", host, []string{"localhost"}, false},
		{"wrong selector", "localhost", []string{host}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaf := issue(&x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: tc.cn}, DNSNames: tc.sans, NotBefore: template.NotBefore, NotAfter: template.NotAfter})
			if err := verify(host, ca, leaf); (err == nil) != tc.pass {
				t.Fatalf("unexpected preflight result: %v", err)
			}
		})
	}
}
