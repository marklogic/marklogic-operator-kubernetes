// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type WorkloadClient interface {
	ObserveHostWorkload(ctx context.Context, group, hostname string) (HostWorkload, error)
}

type HostRetirementClient interface {
	HostPresent(ctx context.Context, group, hostname, id string) (bool, error)
	RemoveHost(ctx context.Context, id string) error
}

type HostWorkload struct {
	HostID         string
	Hostname       string
	ActiveRequests uint64
	QueuedTasks    uint64
	ExecutingTasks uint64
	RequestStates  map[string]uint64
}

func (w HostWorkload) Empty() bool {
	return w.ActiveRequests == 0 && w.QueuedTasks == 0 && w.ExecutingTasks == 0
}

type workloadClient struct {
	manage  *managementClient
	evalURL string
}

func NewWorkloadClient(opts ClientOptions) WorkloadClient {
	return newWorkloadClient(opts)
}

func NewHostRetirementClient(opts ClientOptions) HostRetirementClient {
	return newWorkloadClient(opts)
}

func (c *managementClient) ObserveHostWorkload(ctx context.Context, group, hostname string) (HostWorkload, error) {
	endpoint, err := c.appServicesURL("/v1/eval")
	if err != nil {
		return HostWorkload{}, err
	}
	return (&workloadClient{manage: c, evalURL: endpoint}).ObserveHostWorkload(ctx, group, hostname)
}

func (c *managementClient) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	endpoint, err := c.appServicesURL("/v1/eval")
	if err != nil {
		return false, err
	}
	return (&workloadClient{manage: c, evalURL: endpoint}).HostPresent(ctx, group, hostname, id)
}

func (c *managementClient) RemoveHost(ctx context.Context, id string) error {
	return (&workloadClient{manage: c}).RemoveHost(ctx, id)
}

func newWorkloadClient(opts ClientOptions) *workloadClient {
	base := buildBaseURL(opts.Host, opts.UseTLS)
	scheme := "http"
	if opts.UseTLS {
		scheme = "https"
	}
	host, _, err := net.SplitHostPort(opts.Host)
	if err != nil {
		host = opts.Host
	}
	return &workloadClient{
		manage: &managementClient{
			baseURL: base, username: opts.Username, password: opts.Password, httpClient: buildHTTPClient(opts),
		},
		evalURL: scheme + "://" + net.JoinHostPort(host, "8000") + "/v1/eval",
	}
}

// Only external variable values vary; never interpolate host/group names into code.
const taskWorkloadQuery = `xquery version "1.0-ml";
declare namespace s="http://marklogic.com/xdmp/status/server";
declare variable $host-id as xs:string external;
declare variable $group-name as xs:string external;
let $h := xs:unsignedLong($host-id)
let $g := xdmp:group($group-name)
return
  if (not($h = xdmp:get-dynamic-hosts()) or xdmp:host-group($h) ne $g)
  then fn:error(xs:QName("DRAIN-IDENTITY"))
  else
    let $id := xdmp:server("TaskServer", $g)
    let $s := xdmp:server-status($h, $id)
    return
      if (count($s/s:host-id) ne 1 or $s/s:host-id ne $h or
          count($s/s:server-id) ne 1 or $s/s:server-id ne $id or
          count($s/s:queue-size) ne 1 or count($s/s:threads) ne 1 or
          count($s/s:request-statuses) ne 1)
      then fn:error(xs:QName("DRAIN-INCOMPLETE"))
      else <workload>
        <host-id>{$s/s:host-id/string()}</host-id>
        <hostname>{xdmp:host-name($h)}</hostname>
        <queued-tasks>{$s/s:queue-size/string()}</queued-tasks>
        <threads>{$s/s:threads/string()}</threads>
        <active-tasks>{count($s/s:request-statuses/*)}</active-tasks>
      </workload>`

func (c *workloadClient) ObserveHostWorkload(ctx context.Context, group, hostname string) (HostWorkload, error) {
	if strings.TrimSpace(group) == "" || strings.TrimSpace(hostname) == "" {
		return HostWorkload{}, errors.New("workload observation requires a group and hostname")
	}
	query := url.Values{"group-id": {group}, "view": {"status"}, "format": {"json"}}
	data, err := c.manage.doSafe(ctx, http.MethodGet, "/manage/v2/hosts?"+query.Encode(), nil, http.StatusOK, true)
	if err != nil {
		return HostWorkload{}, err
	}
	id, err := workloadHostID(data, hostname)
	if err != nil {
		return HostWorkload{}, err
	}
	query = url.Values{"group-id": {group}, "host-id": {id}, "format": {"json"}}
	data, err = c.manage.doSafe(ctx, http.MethodGet, "/manage/v2/requests?"+query.Encode(), nil, http.StatusOK, true)
	if err != nil {
		return HostWorkload{}, err
	}
	requests, states, err := parseWorkloadRequests(data)
	if err != nil {
		return HostWorkload{}, err
	}
	tasks, err := c.taskWorkload(ctx, group, id, hostname)
	if err != nil {
		return HostWorkload{}, err
	}
	tasks.ActiveRequests, tasks.RequestStates = requests, states
	return tasks, nil
}

func workloadHostID(data []byte, hostname string) (string, error) {
	var payload any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil || workloadResponseHasError(payload) {
		return "", errors.New("invalid or errored host discovery response")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", errors.New("host discovery response contains trailing data")
	}
	items := extractHostItems(payload)
	id, matches := "", 0
	for _, item := range items {
		if !strings.EqualFold(strings.TrimSuffix(firstString(item, "nameref"), "."), strings.TrimSuffix(hostname, ".")) {
			continue
		}
		matches++
		switch value := item["idref"].(type) {
		case string:
			id = value
		case json.Number:
			id = value.String()
		}
	}
	if n, err := strconv.ParseUint(id, 10, 64); matches != 1 || err != nil || n == 0 {
		return "", errors.New("target host identity is missing, ambiguous or invalid")
	}
	return id, nil
}

func workloadResponseHasError(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "error" || key == "error-response" || key == "errorResponse" || workloadResponseHasError(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if workloadResponseHasError(child) {
				return true
			}
		}
	}
	return false
}

func parseWorkloadRequests(data []byte) (uint64, map[string]uint64, error) {
	var checked any
	if err := json.Unmarshal(data, &checked); err != nil || workloadResponseHasError(checked) {
		return 0, nil, errors.New("invalid or errored request status response")
	}
	type count struct {
		Value *json.Number `json:"value"`
	}
	type requestItem struct {
		Properties struct {
			State struct{ Value string } `json:"request-state"`
		} `json:"item-properties"`
	}
	var response struct {
		List *struct {
			Summary *struct {
				Total *count `json:"total-requests"`
			} `json:"list-summary"`
			Items *struct {
				Count *count          `json:"list-count"`
				Items json.RawMessage `json:"list-item"`
			} `json:"list-items"`
		} `json:"request-default-list"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return 0, nil, errors.New("unparseable request status counters")
	}
	list := response.List
	if list == nil || list.Summary == nil || list.Summary.Total == nil || list.Summary.Total.Value == nil ||
		list.Items == nil || list.Items.Count == nil || list.Items.Count.Value == nil {
		return 0, nil, errors.New("request status counters are incomplete")
	}
	total, err := strconv.ParseUint(string(*list.Summary.Total.Value), 10, 64)
	listed, listErr := strconv.ParseUint(string(*list.Items.Count.Value), 10, 64)
	var items []requestItem
	raw := bytes.TrimSpace(list.Items.Items)
	if len(raw) > 0 && raw[0] == '{' {
		var item requestItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return 0, nil, errors.New("unparseable request status item")
		}
		items = []requestItem{item}
	} else if len(raw) > 0 {
		if err := json.Unmarshal(raw, &items); err != nil {
			return 0, nil, errors.New("unparseable request status items")
		}
	}
	if err != nil || listErr != nil || listed > total || listed != uint64(len(items)) {
		return 0, nil, errors.New("request status is invalid, truncated or inconsistent")
	}
	states := map[string]uint64{}
	for _, item := range items {
		state := strings.TrimSpace(item.Properties.State.Value)
		if state == "" {
			return 0, nil, errors.New("request state is missing")
		}
		states[state]++
	}
	if listed != total {
		// The summary covers all pages; do not present one page's states as totals.
		states = nil
	}
	return total, states, nil
}

func (c *workloadClient) taskWorkload(ctx context.Context, group, id, hostname string) (HostWorkload, error) {
	contentType, data, err := c.evalWorkload(ctx, taskWorkloadQuery, map[string]string{"host-id": id, "group-name": group})
	if err != nil {
		return HostWorkload{}, err
	}
	return parseTaskWorkload(contentType, data, id, hostname)
}

func (c *workloadClient) evalWorkload(ctx context.Context, query string, variables map[string]string) (string, []byte, error) {
	vars, err := json.Marshal(variables)
	if err != nil {
		return "", nil, err
	}
	form := url.Values{"xquery": {query}, "vars": {string(vars)}}
	response, err := c.manage.doRequestWithAuth(ctx, http.MethodPost, c.evalURL,
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "multipart/mixed"}, []byte(form.Encode()))
	if err != nil {
		return "", nil, fmt.Errorf("status evaluation transport failed: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxProbeResponseBytes+1))
	closeErr := response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", nil, &CredentialError{Operation: "POST /v1/eval", StatusCode: response.StatusCode}
	}
	if readErr != nil || closeErr != nil || len(data) > maxProbeResponseBytes {
		return "", nil, errors.New("status response could not be read completely")
	}
	return response.Header.Get("Content-Type"), data, nil
}

func workloadXMLResult(contentType string, data []byte) ([]byte, error) {
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil || kind != "multipart/mixed" || params["boundary"] == "" {
		return nil, errors.New("status response is not a valid multipart result")
	}
	reader := multipart.NewReader(bytes.NewReader(data), params["boundary"])
	part, err := reader.NextPart()
	if err != nil {
		return nil, errors.New("status result is missing")
	}
	kind, _, err = mime.ParseMediaType(part.Header.Get("Content-Type"))
	if err != nil || kind != "application/xml" {
		return nil, errors.New("status result is not XML")
	}
	result, err := io.ReadAll(part)
	if err != nil {
		return nil, errors.New("status result is incomplete")
	}
	if _, err := reader.NextPart(); err != io.EOF {
		return nil, errors.New("status must contain exactly one complete result")
	}
	return result, nil
}

func parseTaskWorkload(contentType string, data []byte, id, hostname string) (HostWorkload, error) {
	result, err := workloadXMLResult(contentType, data)
	if err != nil {
		return HostWorkload{}, err
	}
	var status struct {
		XMLName  xml.Name `xml:"workload"`
		HostID   []string `xml:"host-id"`
		Hostname []string `xml:"hostname"`
		Queued   []string `xml:"queued-tasks"`
		Threads  []string `xml:"threads"`
		Active   []string `xml:"active-tasks"`
	}
	if err := decodeWorkloadXML(result, &status); err != nil || status.XMLName.Space != "" ||
		len(status.HostID) != 1 || status.HostID[0] != id || len(status.Hostname) != 1 ||
		!strings.EqualFold(strings.TrimSuffix(status.Hostname[0], "."), strings.TrimSuffix(hostname, ".")) {
		return HostWorkload{}, errors.New("task status host identity is missing or mismatched")
	}
	values := make([]uint64, 0, 3)
	for _, field := range [][]string{status.Queued, status.Threads, status.Active} {
		if len(field) != 1 {
			return HostWorkload{}, errors.New("task status counters are missing or duplicated")
		}
		n, err := strconv.ParseUint(strings.TrimSpace(field[0]), 10, 64)
		if err != nil {
			return HostWorkload{}, errors.New("task status counters are invalid")
		}
		values = append(values, n)
	}
	return HostWorkload{HostID: id, Hostname: hostname, QueuedTasks: values[0], ExecutingTasks: max(values[1], values[2])}, nil
}

func decodeWorkloadXML(result []byte, target any) error {
	decoder := xml.NewDecoder(bytes.NewReader(result))
	if err := decoder.Decode(target); err != nil {
		return errors.New("invalid status XML")
	}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		whitespace, ok := token.(xml.CharData)
		if err != nil || !ok || strings.TrimSpace(string(whitespace)) != "" {
			return errors.New("status contains unexpected trailing data")
		}
	}
}

const hostMembershipQuery = `xquery version "1.0-ml";
declare variable $host-id as xs:string external;
declare variable $hostname as xs:string external;
declare variable $group-name as xs:string external;
let $id := if ($host-id eq "") then () else xs:unsignedLong($host-id)
let $hosts := xdmp:hosts()
let $named := $hosts[xdmp:host-name(.) eq $hostname]
let $present := $id = $hosts
let $valid :=
  if ($present)
  then xdmp:host-name($id) eq $hostname and
       xdmp:host-group($id) eq xdmp:group($group-name) and
       $id = xdmp:get-dynamic-hosts()
  else true()
return
  if ((if (empty($id)) then exists($named) else exists($named[. ne $id])) or not($valid))
  then fn:error(xs:QName("DRAIN-IDENTITY"))
  else <membership>
    <host-id>{$host-id}</host-id><hostname>{$hostname}</hostname>
    <present>{$present}</present>
  </membership>`

func (c *workloadClient) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	if group == "" || hostname == "" {
		return false, errors.New("host membership observation requires a valid target identity")
	}
	if id != "" {
		if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 {
			return false, errors.New("host membership observation requires a valid target identity")
		}
	}
	contentType, data, err := c.evalWorkload(ctx, hostMembershipQuery, map[string]string{
		"host-id": id, "hostname": hostname, "group-name": group,
	})
	if err != nil {
		return false, err
	}
	result, err := workloadXMLResult(contentType, data)
	if err != nil {
		return false, err
	}
	var status struct {
		XMLName  xml.Name `xml:"membership"`
		HostID   []string `xml:"host-id"`
		Hostname []string `xml:"hostname"`
		Present  []string `xml:"present"`
	}
	if err := decodeWorkloadXML(result, &status); err != nil || status.XMLName.Space != "" ||
		len(status.HostID) != 1 || status.HostID[0] != id || len(status.Hostname) != 1 ||
		status.Hostname[0] != hostname || len(status.Present) != 1 ||
		(status.Present[0] != "true" && status.Present[0] != "false") || (id == "" && status.Present[0] != "false") {
		return false, errors.New("host membership result is incomplete or mismatched")
	}
	return status.Present[0] == "true", nil
}

func (c *workloadClient) RemoveHost(ctx context.Context, id string) error {
	if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 {
		return errors.New("host removal requires a valid host ID")
	}
	cluster, err := c.manage.ResolveClusterName(ctx)
	if err != nil {
		return fmt.Errorf("resolving MarkLogic cluster for host retirement: %w", err)
	}
	return c.manage.RemoveDynamicHost(ctx, cluster, id)
}
