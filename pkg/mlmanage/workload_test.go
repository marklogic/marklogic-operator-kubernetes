// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const workloadTestID = "11167043736970146857"
const workloadTestHost = "enode-1.enode.ml.svc.cluster.local"
const workloadTestGroupID = "11510496086548419121"
const emptyRequests = `{"request-default-list":{"list-summary":{"total-requests":{"value":0}},"list-items":{"list-count":{"value":0}}}}`
const missingWorkloadHost = `{"errorResponse":{"statusCode":"404","messageCode":"XDMP-NOSUCHHOST"}}`

func taskResultJSON(queue, threads, active string) string {
	return fmt.Sprintf(`{"server-status":{
		"id":"16152133037663381665","name":"TaskServer","server-kind":"task",
		"relations":{"relation-group":[
			{"typeref":"groups","relation-count":{"value":1},"relation":[{"idref":%q,"nameref":"enode"}]},
			{"typeref":"hosts","relation-count":{"value":1},"relation":[{"idref":%q,"nameref":%q}]}
		]},
		"status-properties":{"queue-size":{"value":%s},"threads":{"value":%s},
			"queue-limit":{"value":100000},"max-threads":{"value":16},
			"host-detail":[{"relation-id":%q,"requests-count":{"value":%s}}]}
	}}`, workloadTestGroupID, workloadTestID, workloadTestHost, queue, threads, workloadTestID, active)
}

func hostStatusJSON(id, hostname, group string, dynamic bool) string {
	return fmt.Sprintf(`{"host-status":{"id":%q,"name":%q,
		"relations":{"relation-group":[{"typeref":"groups","relation":[{"idref":%q,"nameref":%q}]}]},
		"status-properties":{"online":{"value":true},"status-detail":{"is-dynamic":{"value":%t}}}}}`,
		id, hostname, workloadTestGroupID, group, dynamic)
}

func TestObserveHostWorkloadAuthenticationAndTargetAttribution(t *testing.T) {
	for _, scheme := range []string{"Basic", "Digest"} {
		t.Run(scheme, func(t *testing.T) {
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
				if r.Method != http.MethodGet || r.URL.Query().Get("format") != "json" {
					t.Error("monitoring must use JSON GETs, not App Services evaluation")
				}
				switch r.URL.Path {
				case "/manage/v2/hosts":
					if r.URL.Query().Get("group-id") != "enode" || r.URL.Query().Get("view") != "status" {
						t.Error("host discovery scope is incorrect")
					}
					fmt.Fprintf(w, `{"host-status-list":{"status-list-items":{"status-list-item":[{"nameref":%q,"idref":%s}]}}}`, workloadTestHost, workloadTestID)
				case "/manage/v2/hosts/" + workloadTestID:
					if r.URL.Query().Get("view") != "status" {
						t.Error("host identity must use the status view")
					}
					io.WriteString(w, hostStatusJSON(workloadTestID, workloadTestHost, "enode", true))
				case "/manage/v2/requests":
					if r.URL.Query().Get("host-id") != workloadTestID || r.URL.Query().Get("group-id") != "enode" {
						t.Error("host ID lost precision or request scope changed")
					}
					io.WriteString(w, `{"request-default-list":{"list-summary":{"total-requests":{"value":1}},"list-items":{"list-count":{"value":1},"list-item":[{"item-properties":{"request-state":{"value":"running"}}}]}}}`)
				case "/manage/v2/servers/TaskServer":
					if r.URL.Query().Get("host-id") != workloadTestID || r.URL.Query().Get("group-id") != "enode" ||
						r.URL.Query().Get("view") != "status" {
						t.Error("Task Server status must be host and group filtered")
					}
					io.WriteString(w, taskResultJSON(`"3"`, `"2"`, "1"))
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			opts := ClientOptions{AllowBasicAuth: scheme == "Basic", Host: strings.TrimPrefix(server.URL, "http://"), Username: "user", Password: "password", HTTPClient: server.Client()}
			for _, c := range []WorkloadClient{NewClient(opts), NewWorkloadClient(opts)} {
				work, err := c.ObserveHostWorkload(context.Background(), "enode", workloadTestHost)
				if err != nil || work.HostID != workloadTestID || work.ActiveRequests != 1 || work.QueuedTasks != 3 ||
					work.ExecutingTasks != 2 || work.RequestStates["running"] != 1 || work.Empty() {
					t.Fatalf("incorrect workload: %+v, %v", work, err)
				}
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
	valid := taskResultJSON("0", "0", "0")
	for _, tc := range []struct {
		name, data string
		valid      bool
	}{
		{"idle", valid, true},
		{"string counters", taskResultJSON(`"0"`, `"0"`, `"0"`), true},
		{"numeric IDs", strings.ReplaceAll(strings.ReplaceAll(valid, `"`+workloadTestID+`"`, workloadTestID), `"`+workloadTestGroupID+`"`, workloadTestGroupID), true},
		{"missing queue size", strings.Replace(valid, `"queue-size":{"value":0}`, `"other":{"value":0}`, 1), false},
		{"missing threads", strings.Replace(valid, `"threads":{"value":0}`, `"other":{"value":0}`, 1), false},
		{"missing execution count", strings.Replace(valid, `"requests-count":{"value":0}`, `"other":{"value":0}`, 1), false},
		{"missing host detail", strings.Replace(valid, `"host-detail"`, `"other"`, 1), false},
		{"missing host detail identity", strings.Replace(valid, `"relation-id"`, `"other"`, 1), false},
		{"duplicate queue size", strings.Replace(valid, `"queue-size":{"value":0}`, `"queue-size":{"value":1},"queue-size":{"value":0}`, 1), false},
		{"duplicate counter value", strings.Replace(valid, `"queue-size":{"value":0}`, `"queue-size":{"value":1,"value":0}`, 1), false},
		{"case variant duplicate", strings.Replace(valid, `"queue-size":{"value":0}`, `"queue-size":{"value":1},"QUEUE-SIZE":{"value":0}`, 1), false},
		{"wrong host relation", strings.Replace(valid, workloadTestID, "123", 1), false},
		{"wrong host detail", strings.Replace(valid, `"relation-id":"`+workloadTestID+`"`, `"relation-id":"123"`, 1), false},
		{"wrong hostname", strings.Replace(valid, workloadTestHost, "another-host", 1), false},
		{"wrong group name", strings.Replace(valid, `"nameref":"enode"`, `"nameref":"another-group"`, 1), false},
		{"recreated group", strings.Replace(valid, workloadTestGroupID, "123", 1), false},
		{"wrong server name", strings.Replace(valid, `"name":"TaskServer"`, `"name":"App-Services"`, 1), false},
		{"wrong server kind", strings.Replace(valid, `"server-kind":"task"`, `"server-kind":"http"`, 1), false},
		{"invalid server ID", strings.Replace(valid, `"id":"16152133037663381665"`, `"id":"0"`, 1), false},
		{"group-wide aggregation", strings.Replace(valid, `"relation-count":{"value":1}`, `"relation-count":{"value":2}`, 1), false},
		{"duplicate host details", strings.Replace(valid, `"host-detail":[`, `"host-detail":[{"relation-id":"`+workloadTestID+`","requests-count":{"value":1}},`, 1), false},
		{"multiple host relations", strings.Replace(valid, `"typeref":"hosts","relation-count":{"value":1},"relation":[`,
			`"typeref":"hosts","relation-count":{"value":1},"relation":[{"idref":"123","nameref":"other-host"},`, 1), false},
		{"error envelope", strings.TrimSuffix(valid, "}") + `,"errorResponse":{"statusCode":503}}`, false},
		{"nested view error", strings.Replace(valid, `"requests-count"`, `"view-error":"XDMP-HOSTOFFLINE","requests-count"`, 1), false},
		{"multiple documents", valid + valid, false},
		{"no result", "", false},
		{"unknown shape", `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, err := parseTaskWorkload([]byte(tc.data), "enode", workloadTestGroupID, workloadTestID, workloadTestHost)
			if (err == nil) != tc.valid || tc.valid && !work.Empty() {
				t.Fatalf("workload=%+v error=%v", work, err)
			}
		})
	}
}

func TestTaskStatusRuntimeCounters(t *testing.T) {
	for _, counters := range []struct {
		queue, threads, requests string
		queued, executing        uint64
	}{
		{"7", "2", "1", 7, 2},
		{`"7"`, `"0"`, `"4"`, 7, 4},
		{"0", "0", "0", 0, 0},
	} {
		work, err := parseTaskWorkload([]byte(taskResultJSON(counters.queue, counters.threads, counters.requests)),
			"enode", workloadTestGroupID, workloadTestID, workloadTestHost)
		if err != nil || work.QueuedTasks != counters.queued || work.ExecutingTasks != counters.executing {
			t.Fatalf("runtime counters or capacity were misinterpreted: %+v, %v", work, err)
		}
	}
	for _, invalid := range []string{"-1", `"-1"`, "0.5", `"0.5"`, "1e2", `"1e2"`, "null", `""`, `"unknown"`, `"18446744073709551616"`} {
		for field := range 3 {
			t.Run(fmt.Sprintf("%s/field%d", invalid, field), func(t *testing.T) {
				counters := []string{"0", "0", "0"}
				counters[field] = invalid
				_, err := parseTaskWorkload([]byte(taskResultJSON(counters[0], counters[1], counters[2])),
					"enode", workloadTestGroupID, workloadTestID, workloadTestHost)
				if err == nil {
					t.Fatal("invalid runtime counter must block draining")
				}
			})
		}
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

func TestTaskStatusErrorDoesNotExposeResponseContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "sensitive-query-text")
	}))
	defer server.Close()
	c := &workloadClient{manage: &managementClient{httpClient: server.Client(), baseURL: server.URL}}
	_, err := c.taskWorkload(context.Background(), "enode", workloadTestGroupID, workloadTestID, workloadTestHost)
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "sensitive-query-text") {
		t.Fatalf("error must identify the failure without response text: %v", err)
	}
}

func TestRetirementMembershipRequiresExplicitIdentityBoundAbsence(t *testing.T) {
	valid := hostStatusJSON(workloadTestID, workloadTestHost, "enode", true)
	for _, tc := range []struct {
		name, idBody, nameBody string
		status                 int
		valid, present         bool
	}{
		{"absent", missingWorkloadHost, missingWorkloadHost, 404, true, false},
		{"present", valid, "", 200, true, true},
		{"numeric IDs", strings.ReplaceAll(strings.ReplaceAll(valid, `"`+workloadTestID+`"`, workloadTestID), `"`+workloadTestGroupID+`"`, workloadTestGroupID), "", 200, true, true},
		{"offline but present", strings.Replace(valid, `"online":{"value":true}`, `"online":{"value":false}`, 1), "", 200, true, true},
		{"wrong ID", hostStatusJSON("123", workloadTestHost, "enode", true), "", 200, false, false},
		{"wrong hostname", hostStatusJSON(workloadTestID, "another-host", "enode", true), "", 200, false, false},
		{"wrong group", hostStatusJSON(workloadTestID, workloadTestHost, "other-group", true), "", 200, false, false},
		{"static host", hostStatusJSON(workloadTestID, workloadTestHost, "enode", false), "", 200, false, false},
		{"missing dynamic flag", strings.Replace(valid, `"is-dynamic"`, `"other"`, 1), "", 200, false, false},
		{"unknown status", `{}`, "", 200, false, false},
		{"HTTP success error envelope", missingWorkloadHost, "", 200, false, false},
		{"unconfirmed HTTP 404", `{}`, "", 404, false, false},
		{"other HTTP 404 error", strings.Replace(missingWorkloadHost, "XDMP-NOSUCHHOST", "MANAGE-NOSUCHRESOURCE", 1), "", 404, false, false},
		{"malformed HTTP 404", missingWorkloadHost + `{}`, "", 404, false, false},
		{"contradictory HTTP 404", strings.TrimSuffix(missingWorkloadHost, "}") + `,"host-status":{}}`, "", 404, false, false},
		{"unauthorized", "sensitive-response", "", 401, false, false},
		{"unavailable", "sensitive-response", "", 503, false, false},
		{"hostname rejoined", missingWorkloadHost, hostStatusJSON("123", workloadTestHost, "enode", true), 404, false, false},
		{"hostname lookup failed", missingWorkloadHost, `{}`, 404, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Query().Get("view") != "status" || r.URL.Query().Get("format") != "json" {
					t.Error("membership must use a Management API status GET")
				}
				switch r.URL.Path {
				case "/manage/v2/hosts/" + workloadTestID:
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.idBody)
				case "/manage/v2/hosts/" + workloadTestHost:
					if tc.nameBody == "" {
						t.Error("unexpected hostname lookup")
					}
					if strings.Contains(tc.nameBody, `"host-status"`) {
						w.WriteHeader(http.StatusOK)
					} else {
						w.WriteHeader(http.StatusNotFound)
					}
					io.WriteString(w, tc.nameBody)
				default:
					t.Errorf("unexpected membership endpoint: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			opts := ClientOptions{Host: strings.TrimPrefix(server.URL, "http://"), HTTPClient: server.Client()}
			for _, c := range []HostRetirementClient{NewClient(opts), NewHostRetirementClient(opts)} {
				present, err := c.HostPresent(context.Background(), "enode", workloadTestHost, workloadTestID)
				if (err == nil) != tc.valid || tc.valid && present != tc.present ||
					err != nil && strings.Contains(err.Error(), "sensitive-response") {
					t.Fatalf("present=%t error=%v", present, err)
				}
			}
		})
	}
}

func TestRetirementMembershipRejectsIncompleteResponses(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		for _, failure := range []string{"read", "close", "size"} {
			t.Run(fmt.Sprintf("%d/%s", status, failure), func(t *testing.T) {
				body := &failingBody{reader: strings.NewReader(missingWorkloadHost)}
				switch failure {
				case "read":
					body.readErr = errors.New("sensitive-response")
				case "close":
					body.closeErr = errors.New("sensitive-response")
				case "size":
					body.reader = io.MultiReader(strings.NewReader(missingWorkloadHost), strings.NewReader(strings.Repeat(" ", maxProbeResponseBytes)))
				}
				c := &workloadClient{manage: clientWithBody(status, body)}
				present, err := c.HostPresent(context.Background(), "enode", workloadTestHost, workloadTestID)
				var responseErr *CredentialError
				if present || !errors.As(err, &responseErr) || !responseErr.ResponseIncomplete ||
					strings.Contains(err.Error(), "sensitive-response") {
					t.Fatalf("incomplete response must not establish presence or absence: %t, %v", present, err)
				}
			})
		}
	}
}

func TestWorkloadRejectsUnboundOrOfflineHost(t *testing.T) {
	valid := hostStatusJSON(workloadTestID, workloadTestHost, "enode", true)
	for _, host := range []string{
		strings.Replace(valid, `"online":{"value":true}`, `"online":{"value":false}`, 1),
		strings.Replace(valid, `"online"`, `"missing"`, 1),
		hostStatusJSON(workloadTestID, workloadTestHost, "enode", false),
		hostStatusJSON("123", workloadTestHost, "enode", true),
		hostStatusJSON(workloadTestID, workloadTestHost, "other-group", true),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/manage/v2/hosts":
				fmt.Fprintf(w, `{"host-status-list":{"status-list-items":{"status-list-item":[{"nameref":%q,"idref":%s}]}}}`, workloadTestHost, workloadTestID)
			case "/manage/v2/hosts/" + workloadTestID:
				io.WriteString(w, host)
			default:
				t.Error("work must not be declared idle after a failed host identity/online check")
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		c := &workloadClient{manage: &managementClient{httpClient: server.Client(), baseURL: server.URL}}
		_, err := c.ObserveHostWorkload(context.Background(), "enode", workloadTestHost)
		server.Close()
		if err == nil {
			t.Fatal("invalid host evidence must block workload observation")
		}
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
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprint(present), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/manage/v2/hosts/"+workloadTestHost {
					t.Error("absence lookup must bind the exact hostname without inventing an ID")
				}
				if present {
					io.WriteString(w, hostStatusJSON(workloadTestID, workloadTestHost, "enode", true))
				} else {
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, missingWorkloadHost)
				}
			}))
			defer server.Close()
			c := &workloadClient{manage: &managementClient{httpClient: server.Client(), baseURL: server.URL}}
			found, err := c.HostPresent(context.Background(), "enode", workloadTestHost, "")
			if found || (err == nil) != !present {
				t.Fatalf("found=%t error=%v", found, err)
			}
		})
	}
}
