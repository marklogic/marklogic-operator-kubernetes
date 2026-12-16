// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"k8s.io/apimachinery/pkg/util/wait"
)

// namedTLSGet checks the server's actual certificate against the mounted CA and
// Pod DNS name. Keep credentials inside the test Pod and pass the URL as data.
func namedTLSGet(ctx context.Context, pod, namespace, container, host, path string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("expected an absolute API path")
	}
	script := `exec curl --silent --show-error --fail --max-time 20 --noproxy '*' --cacert /run/secrets/marklogic-certs/cacert.pem --anyauth --user "$(cat /run/secrets/ml-secrets/username):$(cat /run/secrets/ml-secrets/password)" "$1"`
	cmd := exec.CommandContext(ctx, "kubectl", "exec", pod, "-n", namespace, "-c", container, "--", "sh", "-c", script, "--", "https://"+host+path)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("verified HTTPS request to %s failed (check CA and DNS SAN): %w", host, err)
	}
	return string(out), nil
}

// VerifyNamedTLSEndpoints waits for TLS rollout, then checks the actual Admin
// and Manage servers and the certificate inventory, independent of list order.
func VerifyNamedTLSEndpoints(ctx context.Context, pod, namespace, container string, hosts []string) error {
	if len(hosts) == 0 {
		return fmt.Errorf("expected at least one named TLS host")
	}
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		lastErr = checkNamedTLS(hosts, func(host, path string) (string, error) {
			return namedTLSGet(ctx, pod, namespace, container, host, path)
		})
		return lastErr == nil, nil
	})
	if err != nil {
		return fmt.Errorf("waiting for named certificates in %s: %w (last check: %v)", namespace, err, lastErr)
	}
	return nil
}

func checkNamedTLS(hosts []string, get func(host, path string) (string, error)) error {
	var certs string
	for _, host := range hosts {
		if _, err := get(host+":8001", "/admin/v1/timestamp"); err != nil {
			return err
		}
		list, err := get(host+":8002", "/manage/v2/certificates?format=json")
		if err != nil {
			return err
		}
		certs = list
	}
	found := map[string]bool{}
	for _, uri := range gjson.Get(certs, "certificate-default-list.list-items.list-item.#.uriref").Array() {
		detail, err := get(hosts[len(hosts)-1]+":8002", uri.String()+"?format=json")
		if err != nil {
			return err
		}
		if gjson.Get(detail, "certificate-default.temporary").String() == "false" {
			found[gjson.Get(detail, "certificate-default.host-name").String()] = true
		}
	}
	for _, host := range hosts {
		if !found[host] {
			return fmt.Errorf("missing non-temporary certificate for %s", host)
		}
	}
	return nil
}
