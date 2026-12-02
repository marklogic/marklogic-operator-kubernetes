// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (c *managementClient) appServicesURL(path string) (string, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Host == "" {
		return "", fmt.Errorf("invalid management endpoint")
	}
	base.Host = net.JoinHostPort(base.Hostname(), "8000")
	base.Path = path
	return base.String(), nil
}

// GetHostOnline checks one host rather than the cluster-wide offline count.
func (c *managementClient) GetHostOnline(ctx context.Context, host string) (bool, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return false, fmt.Errorf("host is required")
	}
	_, numericErr := strconv.ParseUint(host, 10, 64)
	query := url.Values{"view": {"status"}, "format": {"json"}}
	data, err := c.doSafe(ctx, http.MethodGet, "/manage/v2/hosts/"+url.PathEscape(host)+"?"+query.Encode(), nil, http.StatusOK, true)
	if err != nil {
		return false, err
	}
	var checked any
	if err := json.Unmarshal(data, &checked); err != nil || workloadResponseHasError(checked) {
		return false, fmt.Errorf("invalid or errored host status response")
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
	if numericErr == nil {
		if status.ID == nil || *status.ID != host {
			return false, fmt.Errorf("host status response is for another host")
		}
	} else if status.Name == nil || !strings.EqualFold(*status.Name, host) {
		return false, fmt.Errorf("host status response is for another host")
	}
	return *status.Properties.Online.Value, nil
}
