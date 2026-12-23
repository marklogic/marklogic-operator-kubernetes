// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const (
	partial = `"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList"`
	volumes = `"apiVersion":"v1","kind":"PersistentVolumeList"`
	first   = `"resourceVersion":"42","continue":"a+/=","remainingItemCount":1`
	last    = `"resourceVersion":"42"`
)

func page(kind, meta, items string) string {
	return fmt.Sprintf(`{%s,"metadata":{%s},"items":%s}`, kind, meta, items)
}

// Use the real REST request builder with a transport that cannot access the network.
func probe(t *testing.T, resource string, pages ...string) (int, error) {
	t.Helper()
	next := ""
	handler := transport(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		accept := "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1"
		if resource == "persistentvolumes" {
			accept = "application/json"
		}
		if req.Method != "GET" || req.URL.Path != "/api/v1/"+resource || req.Header.Get("Accept") != accept ||
			query.Get("limit") != "500" || query.Get("continue") != next || len(pages) == 0 {
			t.Fatalf("unexpected inventory request: %s %s %s", req.Method, req.URL, req.Header.Get("Accept"))
		}
		next = "a+/="
		body := pages[0]
		pages = pages[1:]
		code := 200
		if body == "forbidden" {
			code = 403
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)),
			Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})
	client, err := rest.UnversionedRESTClientFor(dynamic.ConfigFor(&rest.Config{
		Host: "https://offline.invalid", Transport: handler,
	}))
	if err != nil {
		t.Fatal(err)
	}
	n, err := count(context.Background(), client, resource, regexp.MustCompile(`^(ml-dynamic-|loki$)`))
	if len(pages) != 0 {
		t.Fatalf("skipped %d pages: %v", len(pages), err)
	}
	return n, err
}

func TestOrphanedTestFixtures(t *testing.T) {
	for _, resource := range resources {
		t.Run(resource, func(t *testing.T) {
			kind := partial
			unrelated := `[{"metadata":{"namespace":"kube-system","name":"ml-dynamic-0"}},{"metadata":{"namespace":"loki-data"}}]`
			matching := `[{"metadata":{"namespace":"ml-dynamic-drain-pvc","deletionTimestamp":"2026-12-14T14:13:38Z"}}]`
			if resource == "persistentvolumes" {
				kind = volumes
				unrelated = `[{"metadata":{"name":"ml-dynamic-0"},"spec":{}},{"spec":{"claimRef":{"namespace":"other","name":"loki"}}}]`
				matching = `[{"spec":{"claimRef":{"namespace":"loki"}}}]`
			}
			for _, rows := range []string{"[]", "null", unrelated} {
				if n, err := probe(t, resource, page(kind, last, rows)); err != nil || n != 0 {
					t.Fatalf("empty or unrelated inventory: %d, %v", n, err)
				}
			}
			if n, err := probe(t, resource, page(kind, first, unrelated), page(kind, last, matching)); err != nil || n != 1 {
				t.Fatalf("missed orphan on second page: %d, %v", n, err)
			}
		})
	}
}

func TestRejectIncompleteInventory(t *testing.T) {
	for name, response := range map[string]string{
		"denied":         "forbidden",
		"truncated":      `{"kind":`,
		"missing items":  `{` + partial + `,"metadata":{` + last + `}}`,
		"non-list items": page(partial, last, "{}"),
		"fallback":       page(`"apiVersion":"v1","kind":"PodList"`, last, "[]"),
		"wrong version":  page(`"apiVersion":"v1","kind":"PartialObjectMetadataList"`, last, "null"),
		"no revision":    page(partial, "", "[]"),
		"new revision":   page(partial, `"resourceVersion":"43"`, "[]"),
		"repeated token": page(partial, first, "[]"),
		"missing token":  page(partial, last+`,"remainingItemCount":1`, "[]"),
		"negative count": page(partial, last+`,"remainingItemCount":-1`, "null"),
		"no namespace":   page(partial, last, "[{}]"),
		"bad namespace":  page(partial, last, `[{"metadata":{"namespace":"bad/name"}}]`),
	} {
		t.Run(name, func(t *testing.T) {
			start := page(partial, first, `[{"metadata":{"namespace":"loki"}}]`)
			if n, err := probe(t, "pods", start, response); err == nil || n != 0 {
				t.Fatalf("accepted partial inventory: %d, %v", n, err)
			}
		})
	}
	if _, err := probe(t, "persistentvolumes", page(partial, last, "null")); err == nil {
		t.Error("metadata alone cannot establish PV claim references")
	}
	for _, rows := range []string{`[{}]`, `[{"spec":{"claimRef":{"name":"pvc"}}}]`} {
		if _, err := probe(t, "persistentvolumes", page(volumes, last, rows)); err == nil {
			t.Error("accepted malformed volume")
		}
	}
}
