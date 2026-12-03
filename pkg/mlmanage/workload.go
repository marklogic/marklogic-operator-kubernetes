// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	manage *managementClient
}

func NewWorkloadClient(opts ClientOptions) WorkloadClient {
	return newWorkloadClient(opts)
}

func NewHostRetirementClient(opts ClientOptions) HostRetirementClient {
	return newWorkloadClient(opts)
}

func (c *managementClient) ObserveHostWorkload(ctx context.Context, group, hostname string) (HostWorkload, error) {
	return (&workloadClient{manage: c}).ObserveHostWorkload(ctx, group, hostname)
}

func (c *managementClient) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	return (&workloadClient{manage: c}).HostPresent(ctx, group, hostname, id)
}

func (c *managementClient) RemoveHost(ctx context.Context, id string) error {
	return (&workloadClient{manage: c}).RemoveHost(ctx, id)
}

func newWorkloadClient(opts ClientOptions) *workloadClient {
	return &workloadClient{
		manage: &managementClient{
			baseURL: buildBaseURL(opts.Host, opts.UseTLS), username: opts.Username, password: opts.Password, httpClient: buildHTTPClient(opts),
		},
	}
}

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
	host, err := c.hostStatus(ctx, id)
	if err != nil {
		return HostWorkload{}, err
	}
	groupID, err := host.bind(group, hostname, id)
	if err != nil {
		return HostWorkload{}, err
	}
	if host.Properties.Online == nil || host.Properties.Online.Value == nil || !*host.Properties.Online.Value {
		return HostWorkload{}, errors.New("target host is offline or its online state is unavailable")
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
	tasks, err := c.taskWorkload(ctx, group, groupID, id, hostname)
	if err != nil {
		return HostWorkload{}, err
	}
	tasks.ActiveRequests, tasks.RequestStates = requests, states
	return tasks, nil
}

func workloadHostID(data []byte, hostname string) (string, error) {
	payload, err := decodeWorkloadJSON(data)
	if err != nil || workloadResponseHasError(payload) {
		return "", errors.New("invalid or errored host discovery response")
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
			key = strings.ToLower(key)
			if key == "error" || key == "error-response" || key == "errorresponse" ||
				key == "view-error" || key == "view-errors" || workloadResponseHasError(child) {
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
	checked, err := decodeWorkloadJSON(data)
	if err != nil || workloadResponseHasError(checked) {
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

type workloadCounter struct {
	Value *json.Number `json:"value"`
}

func (c *workloadCounter) unsigned() (uint64, error) {
	if c == nil || c.Value == nil {
		return 0, errors.New("required status counter is missing")
	}
	n, err := strconv.ParseUint(c.Value.String(), 10, 64)
	if err != nil {
		return 0, errors.New("status counter is not an unsigned integer")
	}
	return n, nil
}

type workloadRelation struct {
	ID   json.Number `json:"idref"`
	Name string      `json:"nameref"`
}

type workloadRelations struct {
	Groups []struct {
		Type  string             `json:"typeref"`
		Count *workloadCounter   `json:"relation-count"`
		Items []workloadRelation `json:"relation"`
	} `json:"relation-group"`
}

func (r workloadRelations) single(kind string) (workloadRelation, error) {
	var result workloadRelation
	matches := 0
	for _, group := range r.Groups {
		if group.Type != kind {
			continue
		}
		matches++
		if len(group.Items) != 1 {
			return result, errors.New("status relation is missing or ambiguous")
		}
		if group.Count != nil {
			count, err := group.Count.unsigned()
			if err != nil || count != 1 {
				return result, errors.New("status relation count is invalid")
			}
		}
		result = group.Items[0]
	}
	n, err := strconv.ParseUint(result.ID.String(), 10, 64)
	if matches != 1 || err != nil || n == 0 || result.Name == "" {
		return workloadRelation{}, errors.New("status relation identity is missing or invalid")
	}
	return result, nil
}

type workloadBool struct {
	Value *bool `json:"value"`
}

type workloadHostStatus struct {
	ID         json.Number       `json:"id"`
	Name       string            `json:"name"`
	Relations  workloadRelations `json:"relations"`
	Properties struct {
		Online *workloadBool `json:"online"`
		Detail struct {
			Dynamic *workloadBool `json:"is-dynamic"`
		} `json:"status-detail"`
	} `json:"status-properties"`
}

func (h *workloadHostStatus) bind(group, hostname, id string) (string, error) {
	if h == nil || h.ID.String() != id || !sameWorkloadHostname(h.Name, hostname) ||
		h.Properties.Detail.Dynamic == nil || h.Properties.Detail.Dynamic.Value == nil || !*h.Properties.Detail.Dynamic.Value {
		return "", errors.New("dynamic host identity is missing or mismatched")
	}
	relation, err := h.Relations.single("groups")
	if err != nil || relation.Name != group {
		return "", errors.New("dynamic host group identity is missing or mismatched")
	}
	return relation.ID.String(), nil
}

func sameWorkloadHostname(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}

func (c *workloadClient) hostStatus(ctx context.Context, lookup string) (*workloadHostStatus, error) {
	path := "/manage/v2/hosts/" + url.PathEscape(lookup)
	operation := http.MethodGet + " " + path
	response, err := c.manage.doRequestWithAuth(ctx, http.MethodGet, c.manage.baseURL+path+"?view=status&format=json",
		map[string]string{"Accept": "application/json"}, nil)
	if err != nil {
		return nil, &CredentialError{Operation: operation}
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxProbeResponseBytes+1))
	closeErr := response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotFound {
		return nil, &CredentialError{Operation: operation, StatusCode: response.StatusCode}
	}
	if readErr != nil || closeErr != nil || len(data) > maxProbeResponseBytes {
		return nil, &CredentialError{Operation: operation, StatusCode: response.StatusCode, ResponseIncomplete: true}
	}
	checked, err := decodeWorkloadJSON(data)
	if err != nil {
		return nil, errors.New("invalid host status response")
	}
	if response.StatusCode == http.StatusNotFound {
		envelope, ok := checked.(map[string]any)
		var missing struct {
			Error *struct {
				Status string `json:"statusCode"`
				Code   string `json:"messageCode"`
			} `json:"errorResponse"`
		}
		if !ok || len(envelope) != 1 || json.Unmarshal(data, &missing) != nil || missing.Error == nil ||
			missing.Error.Status != "404" || missing.Error.Code != "XDMP-NOSUCHHOST" {
			return nil, errors.New("host absence was not explicitly confirmed")
		}
		return nil, nil
	}
	var responseBody struct {
		Host *workloadHostStatus `json:"host-status"`
	}
	if workloadResponseHasError(checked) || json.Unmarshal(data, &responseBody) != nil || responseBody.Host == nil {
		return nil, errors.New("invalid or errored host status response")
	}
	return responseBody.Host, nil
}

func (c *workloadClient) taskWorkload(ctx context.Context, group, groupID, id, hostname string) (HostWorkload, error) {
	query := url.Values{"group-id": {group}, "host-id": {id}, "view": {"status"}, "format": {"json"}}
	data, err := c.manage.doSafe(ctx, http.MethodGet, "/manage/v2/servers/TaskServer?"+query.Encode(), nil, http.StatusOK, true)
	if err != nil {
		return HostWorkload{}, err
	}
	return parseTaskWorkload(data, group, groupID, id, hostname)
}

func parseTaskWorkload(data []byte, group, groupID, id, hostname string) (HostWorkload, error) {
	checked, err := decodeWorkloadJSON(data)
	if err != nil || workloadResponseHasError(checked) {
		return HostWorkload{}, errors.New("invalid or errored task status response")
	}
	var response struct {
		Server *struct {
			ID         json.Number       `json:"id"`
			Name       string            `json:"name"`
			Kind       string            `json:"server-kind"`
			Relations  workloadRelations `json:"relations"`
			Properties struct {
				Queued  *workloadCounter `json:"queue-size"`
				Threads *workloadCounter `json:"threads"`
				Hosts   []struct {
					ID       json.Number      `json:"relation-id"`
					Requests *workloadCounter `json:"requests-count"`
				} `json:"host-detail"`
			} `json:"status-properties"`
		} `json:"server-status"`
	}
	if json.Unmarshal(data, &response) != nil || response.Server == nil {
		return HostWorkload{}, errors.New("task server status is missing or invalid")
	}
	server := response.Server
	serverID, err := strconv.ParseUint(server.ID.String(), 10, 64)
	if err != nil || serverID == 0 || server.Name != "TaskServer" || server.Kind != "task" {
		return HostWorkload{}, errors.New("task server identity is missing or mismatched")
	}
	groupRelation, groupErr := server.Relations.single("groups")
	hostRelation, hostErr := server.Relations.single("hosts")
	if groupErr != nil || hostErr != nil || groupRelation.Name != group || groupRelation.ID.String() != groupID ||
		hostRelation.ID.String() != id || !sameWorkloadHostname(hostRelation.Name, hostname) ||
		len(server.Properties.Hosts) != 1 || server.Properties.Hosts[0].ID.String() != id {
		return HostWorkload{}, errors.New("task status host or group identity is missing or mismatched")
	}
	queue, queueErr := server.Properties.Queued.unsigned()
	threads, threadsErr := server.Properties.Threads.unsigned()
	requests, requestsErr := server.Properties.Hosts[0].Requests.unsigned()
	if queueErr != nil || threadsErr != nil || requestsErr != nil {
		return HostWorkload{}, errors.New("task status counters are missing or invalid")
	}
	return HostWorkload{HostID: id, Hostname: hostname, QueuedTasks: queue, ExecutingTasks: max(threads, requests)}, nil
}

// Reject duplicate fields so a later zero cannot hide a busy counter.
func decodeWorkloadJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := workloadJSONValue(decoder)
	if err != nil {
		return nil, errors.New("invalid or ambiguous status JSON")
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, errors.New("status JSON must be an object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("status JSON contains trailing data")
	}
	return value, nil
}

func workloadJSONValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		value := map[string]any{}
		fields := map[string]bool{}
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := token.(string)
			folded := strings.ToLower(key)
			if !ok || fields[folded] {
				return nil, errors.New("invalid or duplicate status field")
			}
			fields[folded] = true
			child, err := workloadJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			value[key] = child
		}
		_, err := decoder.Token()
		return value, err
	case json.Delim('['):
		var value []any
		for decoder.More() {
			child, err := workloadJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			value = append(value, child)
		}
		_, err := decoder.Token()
		return value, err
	default:
		return token, nil
	}
}

func (c *workloadClient) HostPresent(ctx context.Context, group, hostname, id string) (bool, error) {
	if strings.TrimSpace(group) == "" || strings.TrimSpace(hostname) == "" {
		return false, errors.New("host membership observation requires a valid target identity")
	}
	if id != "" {
		if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 {
			return false, errors.New("host membership observation requires a valid target identity")
		}
	}
	if id != "" {
		host, err := c.hostStatus(ctx, id)
		if err != nil {
			return false, err
		}
		if host != nil {
			if _, err := host.bind(group, hostname, id); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	// A missing ID alone is insufficient: the name may have rejoined with a new ID.
	host, err := c.hostStatus(ctx, hostname)
	if err != nil {
		return false, err
	}
	if host != nil {
		return false, errors.New("hostname is present without the expected host identity")
	}
	return false, nil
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
