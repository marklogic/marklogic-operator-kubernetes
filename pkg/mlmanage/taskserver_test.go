// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func multipartEval(body string) (string, string) {
	return "multipart/mixed; boundary=b0", "--b0\r\nContent-Type: application/json\r\nX-Primitive: object-node()\r\n\r\n" + body + "\r\n--b0--\r\n"
}

// evalClient points the client at a test server whose port stands in for both 8002 and 8000.
func evalClient(t *testing.T, handler http.HandlerFunc) *managementClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
	// appServicesURL always selects port 8000; redirect that port to the test server.
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}}
	client.httpClient = &http.Client{Transport: transport}
	return client
}

func TestGetTaskServerStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		body          string
		status        int
		contentType   string
		want          TaskServerStatus
		wantErr       bool
		wantNoContent string
	}{
		{name: "idle", body: `{"hostId":"18446744073709551615","queueSize":"0","hasRequestStatuses":true,"executing":"0"}`,
			want: TaskServerStatus{HostID: "18446744073709551615"}},
		{name: "busy", body: `{"hostId":"18446744073709551615","queueSize":"32","hasRequestStatuses":true,"executing":"16"}`,
			want: TaskServerStatus{HostID: "18446744073709551615", QueuedTasks: 32, ExecutingTasks: 16}},
		{name: "missing queue", body: `{"hostId":"18446744073709551615","hasRequestStatuses":true,"executing":"0"}`, wantErr: true},
		{name: "missing request statuses", body: `{"hostId":"18446744073709551615","queueSize":"0","hasRequestStatuses":false,"executing":"0"}`, wantErr: true},
		{name: "another host", body: `{"hostId":"1","queueSize":"0","hasRequestStatuses":true,"executing":"0"}`, wantErr: true},
		{name: "malformed count", body: `{"hostId":"18446744073709551615","queueSize":"-1","hasRequestStatuses":true,"executing":"0"}`, wantErr: true},
		{name: "not multipart", body: `{}`, contentType: "application/json", wantErr: true},
		{name: "offline target", body: `XDMP-NOHOST secret-query`, status: http.StatusInternalServerError, wantErr: true, wantNoContent: "secret-query"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := evalClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/eval" || r.Host == "" || !strings.HasSuffix(r.Host, ":8000") {
					t.Errorf("unexpected request %s %s (host %s)", r.Method, r.URL, r.Host)
				}
				body, _ := io.ReadAll(r.Body)
				form, _ := url.ParseQuery(string(body))
				var vars map[string]string
				if err := json.Unmarshal([]byte(form.Get("vars")), &vars); err != nil || vars["hostId"] != "18446744073709551615" || vars["group"] != "dynamic" {
					t.Errorf("unexpected vars %q", form.Get("vars"))
				}
				if !strings.Contains(form.Get("xquery"), "xdmp:server-status") {
					t.Error("expected task server status query")
				}
				contentType, payload := multipartEval(tt.body)
				if tt.contentType != "" {
					contentType, payload = tt.contentType, tt.body
				}
				w.Header().Set("Content-Type", contentType)
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					payload = tt.body
				}
				_, _ = io.WriteString(w, payload)
			})
			got, err := client.GetTaskServerStatus(context.Background(), "dynamic", "18446744073709551615")
			if (err != nil) != tt.wantErr || (!tt.wantErr && got != tt.want) {
				t.Fatalf("got %+v, error %v; want %+v, error %v", got, err, tt.want, tt.wantErr)
			}
			if err != nil && tt.wantNoContent != "" && strings.Contains(err.Error(), tt.wantNoContent) {
				t.Fatal("error must not contain response content")
			}
		})
	}
}

func TestGetTaskServerStatusRejectsInvalidTarget(t *testing.T) {
	t.Parallel()
	client := &managementClient{baseURL: "http://bootstrap:8002"}
	for _, target := range [][2]string{{"", "1"}, {"dynamic", ""}, {"dynamic", "host-1"}} {
		if _, err := client.GetTaskServerStatus(context.Background(), target[0], target[1]); err == nil {
			t.Fatalf("expected error for %q", target)
		}
	}
}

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
