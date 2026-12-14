// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

func TestNamedCertificatePreflight(t *testing.T) {
	const host = "dnode-0.dnode.ns.svc.cluster.local"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	issue := func(cert, issuer *x509.Certificate, pub any, signer *rsa.PrivateKey) []byte {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, cert, issuer, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	ca := issue(&template, &template, &key.PublicKey, key)
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(cn string, sans []string) *x509.Certificate {
		return &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn}, DNSNames: sans, NotBefore: template.NotBefore, NotAfter: template.NotAfter}
	}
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
			cert := issue(leaf(tc.cn, tc.sans), &template, &leafKey.PublicKey, key)
			if err := verify(host, ca, cert); (err == nil) != tc.pass {
				t.Fatalf("unexpected preflight result: %v", err)
			}
		})
	}
	issuerKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer := template
	issuer.Subject = pkix.Name{CommonName: "intermediate"}
	issuer.SerialNumber = big.NewInt(3)
	middle := issue(&issuer, &template, &issuerKey.PublicKey, key)
	named := leaf(host, []string{host})
	signed := issue(named, &issuer, &leafKey.PublicKey, issuerKey)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	full := append(append([]byte{}, signed...), middle...)
	bundle := append(append([]byte{}, middle...), ca...)
	for _, tc := range []struct {
		name      string
		ca, chain []byte
		pass      bool
	}{
		{"root only and full chain", ca, full, false},
		{"root only and leaf", ca, signed, false},
		{"intermediate only and full chain", middle, full, false},
		{"intermediate only and leaf", middle, signed, false},
		{"CA bundle and full chain", bundle, full, true},
		{"CA bundle and leaf", bundle, signed, true},
		{"non RSA named certificate", ca, issue(named, &template, &ecKey.PublicKey, key), false},
		{"empty CA", nil, full, false},
		{"invalid CA", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("invalid")}), full, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := verify(host, tc.ca, tc.chain); (err == nil) != tc.pass {
				t.Fatalf("unexpected preflight result: %v", err)
			}
		})
	}
}
