// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNamedCertificateDNSIdentity(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is required for the E2E certificate generator")
	}
	dir, err := os.MkdirTemp("/tmp", "ml-named-certs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg, err := os.ReadFile("../test_data/dnode_zero_certs/server.cnf")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "server.cnf"), cfg, 0600); err != nil {
		t.Fatal(err)
	}
	if err = GenerateCACertificate(dir); err != nil {
		t.Fatal(err)
	}
	if err = GenerateCertificates(dir, dir); err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, "cacert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid CA")
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	const fqdn = "dnode-0.dnode.marklogic-tlsednode.svc.cluster.local"
	if pair.Leaf.Subject.CommonName != fqdn {
		t.Fatal("wrong CN for the certificate selector")
	}
	if _, err = pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: fqdn}); err != nil {
		t.Fatal(err)
	}
	if err = pair.Leaf.VerifyHostname("another.invalid"); err == nil {
		t.Fatal("incorrect host accepted")
	}
}

func TestNamedTLSRequiresEachHostAndEndpoint(t *testing.T) {
	for _, fail := range []string{"", "a:8001", "b:8002", "missing", "temporary"} {
		t.Run("reject-"+fail, func(t *testing.T) {
			err := checkNamedTLS([]string{"a", "b"}, func(host, path string) (string, error) {
				if host == fail {
					return "", os.ErrPermission
				}
				switch path {
				case "/admin/v1/timestamp":
					return "ok", nil
				case "/manage/v2/certificates?format=json":
					return `{"certificate-default-list":{"list-items":{"list-item":[{"uriref":"/b"},{"uriref":"/a"}]}}}`, nil
				case "/b?format=json":
					if fail == "temporary" {
						return `{"certificate-default":{"host-name":"b","temporary":true}}`, nil
					}
					if fail != "missing" {
						return `{"certificate-default":{"host-name":"b","temporary":false}}`, nil
					}
					fallthrough
				case "/a?format=json":
					return `{"certificate-default":{"host-name":"a","temporary":"false"}}`, nil
				}
				return "", os.ErrInvalid
			})
			if (err == nil) != (fail == "") {
				t.Fatalf("unexpected endpoint check result: %v", err)
			}
		})
	}
}
