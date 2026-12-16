// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Alter only live reads. The cached view always contains a healthy bootstrap.
func bootstrapLiveReader(h *osHarness, after func(any) error) client.Reader {
	return interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			return after(obj)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			return after(list)
		},
	})
}

func TestObjectStorageRejectsUnverifiedWorkload(t *testing.T) {
	for _, scenario := range []string{
		"no live reader", "service UID", "StatefulSet read", "StatefulSet UID", "StatefulSet deleting",
		"StatefulSet owner", "service name", "StatefulSet selector", "Pod read", "Pod UID", "Pod deleting",
		"Pod owner", "Pod controller", "Pod name", "hostname", "subdomain", "labels", "host network", "missing IP",
		"loopback IP", "not running", "list read", "partial list", "missing from list", "Pod changed",
		"duplicate DNS", "duplicate IP",
	} {
		t.Run(scenario, func(t *testing.T) {
			h := newOSHarness(t, nil)
			h.seedBothSecrets()
			cc := h.context()
			now := metav1.Now()
			cc.APIReader = bootstrapLiveReader(h, func(obj any) error {
				switch v := obj.(type) {
				case *corev1.Service:
					if scenario == "service UID" {
						v.UID = ""
					}
				case *appsv1.StatefulSet:
					switch scenario {
					case "StatefulSet read":
						return errors.New(secretMarker)
					case "StatefulSet UID":
						v.UID = ""
					case "StatefulSet deleting":
						v.DeletionTimestamp = &now
					case "StatefulSet owner":
						v.OwnerReferences[0].UID = "previous-group"
					case "service name":
						v.Spec.ServiceName = "other"
					case "StatefulSet selector":
						v.Spec.Selector = nil
					}
				case *corev1.Pod:
					switch scenario {
					case "Pod read":
						return errors.New(secretMarker)
					case "Pod UID":
						v.UID = ""
					case "Pod deleting":
						v.DeletionTimestamp = &now
					case "Pod owner":
						v.OwnerReferences[0].UID = "previous-sts"
					case "Pod controller":
						v.OwnerReferences[0].Controller = nil
					case "Pod name":
						v.Name = "other"
					case "hostname":
						v.Spec.Hostname = "dnode-1"
					case "subdomain":
						v.Spec.Subdomain = "other"
					case "labels":
						v.Labels = nil
					case "host network":
						v.Spec.HostNetwork = true
					case "missing IP":
						v.Status.PodIP = ""
					case "loopback IP":
						v.Status.PodIP = "127.0.0.1"
					case "not running":
						v.Status.Phase = corev1.PodPending
					}
				case *corev1.PodList:
					switch scenario {
					case "list read":
						return errors.New(secretMarker)
					case "partial list":
						v.Continue = "incomplete"
					case "missing from list":
						v.Items = nil
					case "Pod changed":
						v.Items[0].ResourceVersion = "changed"
					case "duplicate DNS", "duplicate IP":
						other := v.Items[0].DeepCopy()
						other.Name, other.UID, other.OwnerReferences = "other", "other-uid", nil
						if scenario == "duplicate DNS" {
							other.Status.PodIP = "192.0.2.11"
						} else {
							other.Spec.Hostname = "other"
						}
						v.Items = append(v.Items, *other)
					}
				}
				return nil
			})
			if scenario == "no live reader" {
				cc.APIReader = nil
			}
			cc.CredentialClientFactory = func(mlmanage.ClientOptions) mlmanage.CredentialClient {
				t.Fatal("created a credential client for an unverified target")
				return nil
			}
			res, err := cc.ReconcileObjectStorage()
			if err != nil || res.RequeueAfter != objectStorageBootstrapRetry || h.creds.probes+len(h.creds.aws)+len(h.creds.azure) != 0 {
				t.Fatalf("unexpected bootstrap attempt or retry: %+v, %v", res, err)
			}
			for _, p := range objectStorageProviders {
				assertPhase(t, h.entry(p), marklogicv1.ObjectStoragePhasePending, marklogicv1.ObjectStorageReasonBootstrapNotReady)
			}
			h.assertNoSecretLeak()
			h.mustReconcile()
			if h.creds.probes != 1 || len(h.creds.aws) != 1 || len(h.creds.azure) != 1 {
				t.Fatal("restoring a verified target must recover without editing either Secret")
			}
		})
	}
}

func TestObjectStorageRechecksBootstrapBeforeEachProvider(t *testing.T) {
	for _, when := range []string{"after probe", "after first PUT"} {
		t.Run(when, func(t *testing.T) {
			h := newOSHarness(t, func(c *marklogicv1.MarklogicCluster) {
				c.Spec.Tls = &marklogicv1.Tls{EnableOnDefaultAppServers: true}
			})
			h.seedBothSecrets()
			cc := h.context()
			cc.APIReader = bootstrapLiveReader(h, func(obj any) error {
				if h.creds.probes == 0 || (when == "after first PUT" && len(h.creds.aws) == 0) {
					return nil
				}
				// A legitimate replacement may have the same name, IP and controller.
				switch v := obj.(type) {
				case *corev1.Pod:
					v.UID = "replacement"
				case *corev1.PodList:
					v.Items[0].UID = "replacement"
				}
				return nil
			})
			res, err := cc.ReconcileObjectStorage()
			wantAWS := 0
			if when == "after first PUT" {
				wantAWS = 1
			}
			if err != nil || res.RequeueAfter != objectStorageBootstrapRetry || h.creds.probes != 1 || len(h.creds.aws) != wantAWS || len(h.creds.azure) != 0 {
				t.Fatalf("reused previous identity: %+v %v probes=%d puts=%d/%d", res, err, h.creds.probes, len(h.creds.aws), len(h.creds.azure))
			}
			assertPhase(t, h.entry(providerAzure), marklogicv1.ObjectStoragePhasePending, marklogicv1.ObjectStorageReasonBootstrapNotReady)
			if _, err := cc.ReconcileObjectStorage(); err != nil || h.creds.probes != 2 || len(h.creds.aws) != 1 || len(h.creds.azure) != 1 {
				t.Fatal("the next reconcile must verify the replacement and apply only pending providers")
			}
		})
	}
}

func TestObjectStoragePinnedTransport(t *testing.T) {
	const host = "dnode-0.dnode.ml-ns.svc.cluster.local"
	ca := x509.NewCertPool()
	for _, tc := range []struct {
		name, ip string
		tls      bool
		roots    *x509.CertPool
	}{
		{"HTTP", "192.0.2.10", false, nil},
		{"self signed", "192.0.2.10", true, nil},
		{"configured CA", "2001:db8::10", true, ca},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := mlmanage.ClientOptions{Host: host, UseTLS: tc.tls, InsecureSkipVerify: tc.tls, RootCAs: tc.roots}
			dialed := ""
			stop := errors.New("synthetic dial")
			c := bootstrapHTTPClient(opts, tc.ip, func(context.Context) error { return nil }, func(_ context.Context, _, addr string) (net.Conn, error) {
				dialed = addr
				return nil, stop
			})
			tr := c.Transport.(*http.Transport)
			if c.CheckRedirect(nil, nil) != http.ErrUseLastResponse || tr.Proxy != nil {
				t.Fatal("redirect or proxy could bypass the verified endpoint")
			}
			if cfg := tr.TLSClientConfig; (cfg != nil) != tc.tls || (tc.tls && (cfg.ServerName != host || cfg.RootCAs != tc.roots || cfg.InsecureSkipVerify != (tc.roots == nil))) {
				t.Fatal("original bootstrap TLS identity or trust policy changed")
			}
			if _, err := tr.DialContext(t.Context(), "tcp", "other:8002"); err == nil || dialed != "" {
				t.Fatal("accepted a different host")
			}
			if _, err := tr.DialContext(t.Context(), "tcp", host+":8002"); !errors.Is(err, stop) || dialed != net.JoinHostPort(tc.ip, "8002") {
				t.Fatal("management connection did not use the verified Pod address")
			}
		})
	}
}

func TestObjectStorageRejectsReplacementWhileConnecting(t *testing.T) {
	connected, peer := net.Pipe()
	defer peer.Close()
	dialed := false
	c := bootstrapHTTPClient(mlmanage.ClientOptions{Host: "bootstrap"}, "192.0.2.10", func(context.Context) error {
		if dialed {
			return errors.New("target changed")
		}
		return nil
	}, func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return connected, nil
	})
	if _, err := c.Transport.(*http.Transport).DialContext(t.Context(), "tcp", "bootstrap:8002"); err == nil || !dialed {
		t.Fatal("failed to reject a changed endpoint")
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal("connection must close before any HTTP or TLS bytes are sent")
	}
}
