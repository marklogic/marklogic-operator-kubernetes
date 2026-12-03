// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetHostOnline(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		body    string
		want    bool
		wantErr bool
	}{
		{name: "online", body: `{"host-status":{"id":"42","status-properties":{"online":{"units":"bool","value":true}}}}`, want: true},
		{name: "offline", body: `{"host-status":{"id":"42","status-properties":{"online":{"units":"bool","value":false}}}}`},
		{name: "missing state", body: `{"host-status":{"id":"42","status-properties":{}}}`, wantErr: true},
		{name: "another host", body: `{"host-status":{"id":"7","status-properties":{"online":{"value":true}}}}`, wantErr: true},
		{name: "error envelope", body: `{"host-status":{"id":"42","status-properties":{"online":{"value":true}}},"error":"XDMP-HOSTOFFLINE"}`, wantErr: true},
	}
	t.Run("by name", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/manage/v2/hosts/node-0.node.ns.svc.cluster.local" {
				t.Errorf("unexpected request %s", r.URL)
			}
			_, _ = io.WriteString(w, `{"host-status":{"id":"42","name":"node-0.node.ns.svc.cluster.local","status-properties":{"online":{"value":true}}}}`)
		}))
		defer server.Close()
		client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
		if online, err := client.GetHostOnline(context.Background(), "node-0.node.ns.svc.cluster.local"); err != nil || !online {
			t.Fatalf("online %v, error %v", online, err)
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/manage/v2/hosts/42" || r.URL.Query().Get("view") != "status" {
					t.Errorf("unexpected request %s", r.URL)
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
			got, err := client.GetHostOnline(context.Background(), "42")
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("got %v, error %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
