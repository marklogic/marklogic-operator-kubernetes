// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

// Command inventory counts test fixtures independently of Namespace existence.
// Only aggregate counts cross the process boundary.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type reference struct {
	Namespace string `json:"namespace"`
}

// PV claim references are outside metadata. Ignore all other volume fields.
type item struct {
	Metadata reference `json:"metadata"`
	Spec     *struct {
		ClaimRef *reference `json:"claimRef"`
	} `json:"spec"`
}

var resources = [...]string{"pods", "persistentvolumeclaims", "persistentvolumes", "configmaps", "serviceaccounts"}

func count(ctx context.Context, c rest.Interface, resource string, matches *regexp.Regexp) (int, error) {
	// Do not fall back to full workload objects. kubectl's template printer
	// requests full JSON and flattens the original per-page ListMeta.
	accept := "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1"
	version, kind := "meta.k8s.io/v1", "PartialObjectMetadataList"
	volumes := resource == "persistentvolumes"
	if volumes {
		accept, version, kind = "application/json", "v1", "PersistentVolumeList"
	}
	var total int
	var token, revision string
	seen := make(map[string]bool)
	for {
		req := c.Get().AbsPath("/api/v1", resource).SetHeader("Accept", accept).Param("limit", "500")
		if token != "" {
			req.Param("continue", token)
		}
		body, err := req.DoRaw(ctx)
		if err != nil {
			return 0, err
		}
		var page struct {
			metav1.TypeMeta
			Metadata metav1.ListMeta `json:"metadata"`
			Items    json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return 0, err
		}
		meta := page.Metadata
		if page.APIVersion != version || page.Kind != kind || meta.ResourceVersion == "" ||
			(revision != "" && meta.ResourceVersion != revision) || seen[meta.Continue] {
			return 0, errors.New("invalid inventory page")
		}
		if n := meta.RemainingItemCount; n != nil && (*n < 0 || *n > 0 && meta.Continue == "") {
			return 0, errors.New("incomplete inventory")
		}
		// Empty metadata lists can encode their nil slice as null. An
		// omitted items field still fails decoding.
		var rows []item
		if err := json.Unmarshal(page.Items, &rows); err != nil {
			return 0, err
		}
		for _, row := range rows {
			ns := row.Metadata.Namespace
			if volumes {
				if row.Spec == nil {
					return 0, errors.New("missing volume spec")
				}
				if row.Spec.ClaimRef == nil {
					continue
				}
				ns = row.Spec.ClaimRef.Namespace
			}
			if len(validation.IsDNS1123Label(ns)) != 0 {
				return 0, errors.New("invalid namespace")
			}
			if matches.MatchString(ns) {
				total++
			}
		}
		if meta.Continue == "" {
			return total, nil
		}
		revision, token = meta.ResourceVersion, meta.Continue
		seen[token] = true
	}
}

func inventory(ctx context.Context, expected, pattern string) (map[string]int, error) {
	matches, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	raw, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil || raw.CurrentContext != expected || expected == "" {
		return nil, errors.New("unexpected Kubernetes context")
	}
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, expected, nil, nil).ClientConfig()
	if err != nil {
		return nil, err
	}
	c, err := rest.UnversionedRESTClientFor(dynamic.ConfigFor(cfg))
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, resource := range resources {
		counts[resource], err = count(ctx, c, resource, matches)
		if err != nil {
			return nil, err
		}
	}
	return counts, nil
}

func main() {
	if len(os.Args) != 3 {
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	counts, err := inventory(ctx, os.Args[1], os.Args[2])
	cancel()
	if err != nil || json.NewEncoder(os.Stdout).Encode(counts) != nil {
		fmt.Fprintln(os.Stderr, "could not verify the EKS test inventory")
		os.Exit(1)
	}
}
