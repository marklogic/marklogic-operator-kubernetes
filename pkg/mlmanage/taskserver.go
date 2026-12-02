// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"bytes"
	"context"
	"encoding/json"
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

// appServicesPort is the bootstrap App-Services port that serves /v1/eval. E-nodes are not assumed
// to have an App-Services server, so the query runs on the bootstrap host and names the target.
const appServicesPort = "8000"

// taskServerStatusQuery reads the Task Server status of an explicit target host. It evaluates on
// the bootstrap host; xdmp:server-status fails rather than returning an empty status when the
// target is unknown or unreachable.
const taskServerStatusQuery = `xquery version "1.0-ml";
declare namespace s = "http://marklogic.com/xdmp/status/server";
declare variable $hostId as xs:string external;
declare variable $group as xs:string external;
let $status := xdmp:server-status(xs:unsignedLong($hostId), xdmp:server("TaskServer", xdmp:group($group)))
return xdmp:to-json(map:new((
  map:entry("hostId", fn:string($status/s:host-id)),
  map:entry("queueSize", fn:string($status/s:queue-size)),
  map:entry("hasRequestStatuses", fn:exists($status/s:request-statuses)),
  map:entry("executing", fn:string(fn:count($status/s:request-statuses/s:request-status)))
)))`

// GetTaskServerStatus reports queued and executing tasks on the target host's Task Server.
func (c *managementClient) GetTaskServerStatus(ctx context.Context, groupName, hostID string) (TaskServerStatus, error) {
	if strings.TrimSpace(groupName) == "" || strings.TrimSpace(hostID) == "" {
		return TaskServerStatus{}, fmt.Errorf("group name and host ID are required for task observation")
	}
	if _, err := strconv.ParseUint(hostID, 10, 64); err != nil {
		return TaskServerStatus{}, fmt.Errorf("invalid host ID for task observation")
	}
	endpoint, err := c.appServicesURL("/v1/eval")
	if err != nil {
		return TaskServerStatus{}, err
	}
	vars, err := json.Marshal(map[string]string{"hostId": hostID, "group": groupName})
	if err != nil {
		return TaskServerStatus{}, err
	}
	form := url.Values{"xquery": {taskServerStatusQuery}, "vars": {string(vars)}}
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "multipart/mixed"}
	resp, err := c.doRequestWithAuth(ctx, http.MethodPost, endpoint, headers, []byte(form.Encode()))
	if err != nil {
		return TaskServerStatus{}, fmt.Errorf("task observation failed: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseBytes+1))
	closeErr := resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TaskServerStatus{}, &TaskObservationError{StatusCode: resp.StatusCode}
	}
	if readErr != nil || closeErr != nil || len(data) > maxProbeResponseBytes {
		return TaskServerStatus{}, fmt.Errorf("task observation response incomplete: %w", errors.Join(readErr, closeErr))
	}
	body, err := singleMultipartBody(resp.Header.Get("Content-Type"), data)
	if err != nil {
		return TaskServerStatus{}, err
	}
	var payload struct {
		HostID             *string `json:"hostId"`
		QueueSize          *string `json:"queueSize"`
		HasRequestStatuses *bool   `json:"hasRequestStatuses"`
		Executing          *string `json:"executing"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return TaskServerStatus{}, fmt.Errorf("invalid task observation response")
	}
	if payload.HostID == nil || payload.QueueSize == nil || payload.HasRequestStatuses == nil || payload.Executing == nil || !*payload.HasRequestStatuses {
		return TaskServerStatus{}, fmt.Errorf("task observation response is missing fields")
	}
	if *payload.HostID != hostID {
		return TaskServerStatus{}, fmt.Errorf("task observation response is for host %q, not the target", *payload.HostID)
	}
	queued, err := strconv.ParseUint(*payload.QueueSize, 10, 64)
	if err != nil {
		return TaskServerStatus{}, fmt.Errorf("invalid queued task count in task observation response")
	}
	executing, err := strconv.ParseUint(*payload.Executing, 10, 64)
	if err != nil {
		return TaskServerStatus{}, fmt.Errorf("invalid executing task count in task observation response")
	}
	return TaskServerStatus{HostID: hostID, QueuedTasks: queued, ExecutingTasks: executing}, nil
}

// TaskObservationError reports an HTTP failure without the response, which may contain query text.
type TaskObservationError struct {
	StatusCode int
}

func (e *TaskObservationError) Error() string {
	return fmt.Sprintf("task observation returned status %d", e.StatusCode)
}

func (c *managementClient) appServicesURL(path string) (string, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Host == "" {
		return "", fmt.Errorf("invalid management endpoint")
	}
	host := base.Hostname()
	base.Host = net.JoinHostPort(host, appServicesPort)
	base.Path = path
	return base.String(), nil
}

// singleMultipartBody returns the only part of a /v1/eval response.
func singleMultipartBody(contentType string, data []byte) ([]byte, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return nil, fmt.Errorf("unexpected task observation response type")
	}
	reader := multipart.NewReader(bytes.NewReader(data), params["boundary"])
	var body []byte
	parts := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid task observation response")
		}
		parts++
		body, err = io.ReadAll(part)
		if err != nil {
			return nil, fmt.Errorf("invalid task observation response")
		}
	}
	if parts != 1 {
		return nil, fmt.Errorf("task observation response has %d results, want 1", parts)
	}
	return body, nil
}

// GetHostOnline reports whether MarkLogic considers the host online. The host is identified by
// its numeric host ID or by its host name.
func (c *managementClient) GetHostOnline(ctx context.Context, host string) (bool, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return false, fmt.Errorf("host is required")
	}
	_, numericErr := strconv.ParseUint(host, 10, 64)
	byID := numericErr == nil
	query := url.Values{"view": {"status"}, "format": {"json"}}
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/hosts/"+url.PathEscape(host), query, nil, http.StatusOK)
	if err != nil {
		return false, err
	}
	var payload struct {
		Status *struct {
			ID         *string `json:"id"`
			Name       *string `json:"name"`
			Properties *struct {
				Online *struct {
					Value *bool `json:"value"`
				} `json:"online"`
			} `json:"status-properties"`
		} `json:"host-status"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return false, fmt.Errorf("invalid host status response")
	}
	status := payload.Status
	if status == nil || status.Properties == nil || status.Properties.Online == nil || status.Properties.Online.Value == nil {
		return false, fmt.Errorf("host status response is missing the online state")
	}
	if (byID && (status.ID == nil || *status.ID != host)) || (!byID && (status.Name == nil || !strings.EqualFold(*status.Name, host))) {
		return false, fmt.Errorf("host status response is for another host")
	}
	return *status.Properties.Online.Value, nil
}
