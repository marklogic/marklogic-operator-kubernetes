// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/x509"
	"fmt"
	"strings"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Only the bootstrap group's path routing setting determines how its Manage
// server authenticates. A dynamic group may have a different routing override.
func bootstrapManagementSettings(cluster *marklogicv1.MarklogicCluster) (*marklogicv1.Tls, bool) {
	for _, group := range cluster.Spec.MarkLogicGroups {
		if group == nil || !group.IsBootstrap {
			continue
		}
		tls := cluster.Spec.Tls
		if group.Tls != nil {
			tls = group.Tls
		}
		pathBased := generateMarkLogicClusterParams(cluster).PathBasedRouting
		if group.HAProxy != nil && group.HAProxy.PathBasedRouting != nil {
			pathBased = *group.HAProxy.PathBasedRouting
		}
		return tls, pathBased
	}
	return nil, false
}

func managementOptions(ctx context.Context, reader client.Reader, namespace, host, user, password string, tls *marklogicv1.Tls, allowBasic bool) (mlmanage.ClientOptions, error) {
	opts := mlmanage.ClientOptions{Host: host, Username: user, Password: password, AllowBasicAuth: allowBasic}
	if tls == nil || !tls.EnableOnDefaultAppServers {
		return opts, nil
	}
	opts.UseTLS = true
	if tls.CaSecretName == "" {
		// Operator-generated self-signed certificates have no configured trust anchor.
		opts.InsecureSkipVerify = true
		return opts, nil
	}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: tls.CaSecretName}, secret); err != nil {
		return mlmanage.ClientOptions{}, fmt.Errorf("reading Management API CA Secret: %w", err)
	}
	opts.RootCAs = x509.NewCertPool()
	if !opts.RootCAs.AppendCertsFromPEM(secret.Data["cacert.pem"]) {
		return mlmanage.ClientOptions{}, fmt.Errorf("Management API CA Secret %s has no valid cacert.pem", tls.CaSecretName)
	}
	return opts, nil
}

func (oc *OperatorContext) dynamicManagementOptions(user, password string) (mlmanage.ClientOptions, error) {
	group := oc.MarklogicGroup
	host := strings.TrimSpace(group.Spec.BootstrapHost)
	tls := group.Spec.Tls
	allowBasic := false
	cluster, err := oc.owningCluster()
	if err != nil {
		return mlmanage.ClientOptions{}, err
	}
	if cluster != nil {
		if expected, _, err := bootstrapManagementEndpoint(cluster); err == nil && host == expected {
			bootstrapTLS, pathBased := bootstrapManagementSettings(cluster)
			allowBasic = pathBased
			// A TLS bootstrap uses its own trust settings, even for a
			// self-signed certificate. Never fall back from TLS to HTTP.
			if bootstrapTLS != nil && bootstrapTLS.EnableOnDefaultAppServers {
				tls = bootstrapTLS
			}
		}
	}
	return managementOptions(oc.Ctx, oc.drainReader(), group.Namespace, host, user, password, tls, allowBasic)
}
