// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
)

const workloadTestID = "11167043736970146857"
const workloadTestHost = "enode-1.enode.ml.svc.cluster.local"
const emptyRequests = `{"request-default-list":{"list-summary":{"total-requests":{"value":0}},"list-items":{"list-count":{"value":0}}}}`

func taskResultXML(queue, threads, active string) string {
	return fmt.Sprintf(`<workload><host-id>%s</host-id><hostname>%s</hostname><queued-tasks>%s</queued-tasks><threads>%s</threads><active-tasks>%s</active-tasks></workload>`,
		workloadTestID, workloadTestHost, queue, threads, active)
}

func taskMultipart(t *testing.T, results ...string) (string, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, result := range results {
		part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/xml"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, result); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return "multipart/mixed; boundary=" + writer.Boundary(), body.Bytes()
}

func TestObserveHostWorkloadAuthenticationAndTargetAttribution(t *testing.T) {
	for _, scheme := range []string{"Basic", "Digest"} {
		t.Run(scheme, func(t *testing.T) {
			contentType, body := taskMultipart(t, taskResultXML("3", "2", "1"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "" {
					challenge := `Basic realm="public"`
					if scheme == "Digest" {
						challenge = `Digest realm="manage", nonce="nonce", qop="auth"`
					}
					w.Header().Set("WWW-Authenticate", challenge)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if !strings.HasPrefix(r.Header.Get("Authorization"), scheme+" ") {
					t.Error("authentication method changed")
				}
				switch r.URL.Path {
				case "/manage/v2/hosts":
					if r.URL.Query().Get("group-id") != "enode" || r.URL.Query().Get("view") != "status" {
						t.Error("host discovery scope is incorrect")
					}
					fmt.Fprintf(w, `{"host-status-list":{"status-list-items":{"status-list-item":[{"nameref":%q,"idref":%s}]}}}`, workloadTestHost, workloadTestID)
				case "/manage/v2/requests":
					if r.URL.Query().Get("host-id") != workloadTestID || r.URL.Query().Get("group-id") != "enode" {
						t.Error("host ID lost precision or request scope changed")
					}
					io.WriteString(w, `{"request-default-list":{"list-summary":{"total-requests":{"value":1}},"list-items":{"list-count":{"value":1},"list-item":[{"item-properties":{"request-state":{"value":"running"}}}]}}}`)
				case "/v1/eval":
					if r.Method != http.MethodPost || r.ParseForm() != nil || r.Form.Get("xquery") != taskWorkloadQuery {
						t.Error("evaluation must submit the fixed read-only query")
					}
					var vars map[string]string
					if err := json.Unmarshal([]byte(r.Form.Get("vars")), &vars); err != nil || vars["host-id"] != workloadTestID || vars["group-name"] != "enode" {
						t.Error("evaluation variables do not identify the target")
					}
					w.Header().Set("Content-Type", contentType)
					w.Write(body)
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			c := &workloadClient{
				manage:  &managementClient{baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()},
				evalURL: server.URL + "/v1/eval",
			}
			work, err := c.ObserveHostWorkload(context.Background(), "enode", workloadTestHost)
			if err != nil || work.HostID != workloadTestID || work.ActiveRequests != 1 || work.QueuedTasks != 3 ||
				work.ExecutingTasks != 2 || work.RequestStates["running"] != 1 || work.Empty() {
				t.Fatalf("incorrect workload: %+v, %v", work, err)
			}
		})
	}
}

func TestRequestStatusRequiresCompleteCountsAndNoErrors(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		valid      bool
	}{
		{"idle", emptyRequests, true},
		{"missing counters", `{}`, false},
		{"HTTP success with offline error", strings.TrimSuffix(emptyRequests, "}") + `,"error":"XDMP-HOSTOFFLINE"}`, false},
		{"HTTP success with error envelope", strings.TrimSuffix(emptyRequests, "}") + `,"errorResponse":{"statusCode":503}}`, false},
		{"missing list count", strings.Replace(emptyRequests, `"list-count":{"value":0}`, `"other":0`, 1), false},
		{"inconsistent list count", strings.Replace(emptyRequests, `"list-count":{"value":0}`, `"list-count":{"value":1}`, 1), false},
		{"negative count", strings.ReplaceAll(emptyRequests, `"value":0`, `"value":-1`), false},
		{"fractional count", strings.ReplaceAll(emptyRequests, `"value":0`, `"value":0.5`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, _, err := parseWorkloadRequests([]byte(tc.data))
			if (err == nil) != tc.valid || tc.valid && count != 0 {
				t.Fatalf("count=%d error=%v", count, err)
			}
		})
	}
}

func TestRequestStatusPaginationUsesSummaryAndOmitsPartialStates(t *testing.T) {
	for _, items := range []string{
		`[{"item-properties":{"request-state":{"value":"running"}}}]`,
		`{"item-properties":{"request-state":{"value":"running"}}}`,
	} {
		data := `{"request-default-list":{"list-summary":{"total-requests":{"value":200}},"list-items":{"list-count":{"value":1},"list-item":` + items + `}}}`
		count, states, err := parseWorkloadRequests([]byte(data))
		if err != nil || count != 200 || states != nil {
			t.Fatalf("count=%d states=%v error=%v", count, states, err)
		}
	}
}
func TestTaskStatusRejectsIncompleteOrMismatchedResults(t *testing.T) {
	valid := taskResultXML("0", "0", "0")
	for _, tc := range []struct {
		name    string
		results []string
		valid   bool
	}{
		{"idle", []string{valid}, true},
		{"missing queue size", []string{strings.Replace(valid, "<queued-tasks>0</queued-tasks>", "", 1)}, false},
		{"missing execution count", []string{strings.Replace(valid, "<active-tasks>0</active-tasks>", "", 1)}, false},
		{"duplicate queue size", []string{strings.Replace(valid, "<queued-tasks>0</queued-tasks>", "<queued-tasks>1</queued-tasks><queued-tasks>0</queued-tasks>", 1)}, false},
		{"wrong host", []string{strings.Replace(valid, workloadTestID, "123", 1)}, false},
		{"wrong hostname", []string{strings.Replace(valid, workloadTestHost, "another-host", 1)}, false},
		{"negative tasks", []string{taskResultXML("-1", "0", "0")}, false},
		{"multiple results", []string{valid, valid}, false},
		{"multiple XML documents", []string{valid + `<error>offline</error>`}, false},
		{"no results", nil, false},
		{"error result", []string{`<error>internal-error</error>`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType, body := taskMultipart(t, tc.results...)
			work, err := parseTaskWorkload(contentType, body, workloadTestID, workloadTestHost)
			if (err == nil) != tc.valid || tc.valid && !work.Empty() {
				t.Fatalf("workload=%+v error=%v", work, err)
			}
		})
	}
}

func TestWorkloadHostRequiresExactUnambiguousIdentity(t *testing.T) {
	item := fmt.Sprintf(`{"nameref":%q,"idref":%q}`, workloadTestHost, workloadTestID)
	for _, tc := range []struct {
		name, items string
		valid       bool
	}{
		{"exact large ID", item, true},
		{"duplicate identity", item + "," + item, false},
		{"short hostname", strings.Replace(item, workloadTestHost, "enode-1", 1), false},
		{"invalid ID", strings.Replace(item, workloadTestID, "-1", 1), false},
		{"missing host", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(`{"host-status-list":{"status-list-items":{"status-list-item":[` + tc.items + `]}}}`)
			id, err := workloadHostID(data, workloadTestHost)
			if (err == nil) != tc.valid || tc.valid && id != workloadTestID {
				t.Fatalf("host ID=%s error=%v", id, err)
			}
		})
	}
}

func TestTaskEvaluationErrorDoesNotExposeResponseContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "sensitive-query-text")
	}))
	defer server.Close()
	c := &workloadClient{manage: &managementClient{httpClient: server.Client()}, evalURL: server.URL}
	_, err := c.taskWorkload(context.Background(), "enode", workloadTestID, workloadTestHost)
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "sensitive-query-text") {
		t.Fatalf("error must identify the failure without response text: %v", err)
	}
}

func TestRetirementMembershipRequiresExplicitIdentityBoundAbsence(t *testing.T) {
	valid := fmt.Sprintf(`<membership><host-id>%s</host-id><hostname>%s</hostname><present>false</present></membership>`, workloadTestID, workloadTestHost)
	for _, tc := range []struct {
		name, xml      string
		valid, present bool
	}{
		{"absent", valid, true, false},
		{"present", strings.Replace(valid, "false", "true", 1), true, true},
		{"wrong identity", strings.Replace(valid, workloadTestID, "123", 1), false, false},
		{"missing presence", strings.Replace(valid, "<present>false</present>", "", 1), false, false},
		{"unknown presence", strings.Replace(valid, "false", "unknown", 1), false, false},
		{"error result", "<error>offline</error>", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType, body := taskMultipart(t, tc.xml)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil || r.Form.Get("xquery") != hostMembershipQuery {
					t.Error("membership must use the fixed read-only evaluation")
				}
				var vars map[string]string
				if err := json.Unmarshal([]byte(r.Form.Get("vars")), &vars); err != nil ||
					vars["host-id"] != workloadTestID || vars["hostname"] != workloadTestHost || vars["group-name"] != "enode" {
					t.Error("membership evaluation target is incorrect")
				}
				w.Header().Set("Content-Type", contentType)
				w.Write(body)
			}))
			defer server.Close()
			c := &workloadClient{manage: &managementClient{httpClient: server.Client()}, evalURL: server.URL}
			present, err := c.HostPresent(context.Background(), "enode", workloadTestHost, workloadTestID)
			if (err == nil) != tc.valid || tc.valid && present != tc.present {
				t.Fatalf("present=%t error=%v", present, err)
			}
		})
	}
}

func TestRetirementRemovalUsesResolvedMarkLogicCluster(t *testing.T) {
	var removed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manage/v2/clusters":
			io.WriteString(w, `{"cluster-default-list":{"list-items":{"list-item":[{"nameref":"actual-marklogic-cluster"}]}}}`)
		case "/manage/v2/clusters/actual-marklogic-cluster/dynamic-hosts":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodDelete ||
				string(body) != "<dynamic-hosts><dynamic-host>"+workloadTestID+"</dynamic-host></dynamic-hosts>" {
				t.Error("removal must contain only the selected host ID")
			}

			removed.Store(true)
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected retirement endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c := &workloadClient{manage: &managementClient{httpClient: server.Client(), baseURL: server.URL}}
	if err := c.RemoveHost(context.Background(), workloadTestID); err != nil || !removed.Load() {
		t.Fatalf("removal was not sent to the resolved cluster: %v", err)
	}
}

func TestMembershipWithoutKnownIDOnlyAcceptsConfirmedAbsence(t *testing.T) {
	for _, present := range []string{"false", "true"} {
		t.Run(present, func(t *testing.T) {
			contentType, body := taskMultipart(t, fmt.Sprintf(`<membership><host-id></host-id><hostname>%s</hostname><present>%s</present></membership>`, workloadTestHost, present))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var vars map[string]string
				if err := json.Unmarshal([]byte(r.Form.Get("vars")), &vars); err != nil || vars["host-id"] != "" || vars["hostname"] != workloadTestHost {
					t.Error("absence lookup must bind the exact hostname without inventing an ID")
				}
				w.Header().Set("Content-Type", contentType)
				w.Write(body)
			}))
			defer server.Close()
			c := &workloadClient{manage: &managementClient{httpClient: server.Client()}, evalURL: server.URL}
			found, err := c.HostPresent(context.Background(), "enode", workloadTestHost, "")
			if found || (err == nil) != (present == "false") {
				t.Fatalf("found=%t error=%v", found, err)
			}
		})
	}
}
