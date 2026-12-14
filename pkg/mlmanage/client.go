// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"bytes"
	"context"
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type Client interface {
	WorkloadClient
	HostRetirementClient
	ListHostsStatus(ctx context.Context) ([]HostStatus, error)
	GetHostGroupName(ctx context.Context, hostName string) (string, error)
	GetGroup(ctx context.Context, groupName string) (GroupInfo, error)
	CreateGroup(ctx context.Context, groupName string) error
	EnableDynamicHosts(ctx context.Context, groupName string) error
	EnableAdminAPITokenAuthentication(ctx context.Context, groupName string) error
	EnsureManageAdminUser(ctx context.Context, username, password string) error
	ResolveClusterName(ctx context.Context) (string, error)
	RequestDynamicHostToken(ctx context.Context, clusterName, groupName, hostFQDN, duration string) (string, error)
	JoinDynamicHost(ctx context.Context, hostFQDN, podIP, token string) error
	ListGroupHosts(ctx context.Context, groupName string) ([]GroupHost, error)
	GetHostOnline(ctx context.Context, hostID string) (bool, error)
	RemoveDynamicHost(ctx context.Context, clusterName, hostID string) error
	ImportCertificateAuthority(ctx context.Context, authorityPEM string) error
	EnsureOAuthExternalSecurity(ctx context.Context, config OAuthExternalSecurityConfig) error
	EnsureOAuthAppServer(ctx context.Context, config OAuthAppServerConfig) error
}

type ClientOptions struct {
	Host               string
	Username           string
	Password           string
	UseTLS             bool
	InsecureSkipVerify bool
	RootCAs            *x509.CertPool
	// AllowBasicAuth is only for bootstrap servers configured for Basic authentication.
	AllowBasicAuth bool
	HTTPClient     *http.Client
}

type HostStatus struct {
	Name    string
	Online  bool
	Version string
}

type GroupInfo struct {
	Exists      bool
	ForestCount int
}

type GroupHost struct {
	Name   string
	HostID string
	Online bool
}

type OAuthExternalSecurityConfig struct {
	Name                   string
	Authentication         string
	Authorization          string
	CacheTimeout           int
	FlowType               string
	Vendor                 string
	AuthorizationServerURI string
	TokenServerURI         string
	ClientID               string
	ClientSecret           string
	RedirectURI            string
	TokenType              string
	UsernameAttribute      string
	RoleAttribute          string
	JWTIssuerURI           string
	JWTAlgorithm           string
	JWKSURI                string
}

type OAuthAppServerConfig struct {
	Name                   string
	Group                  string
	Root                   string
	Port                   int
	ContentDatabase        string
	ExternalSecurityName   string
	TLSCertificateTemplate string
}

type managementClient struct {
	allowBasicAuth bool
	baseURL        string
	username       string
	password       string
	httpClient     *http.Client
}

func NewClient(opts ClientOptions) Client {
	return newManagementClient(opts)
}

func newManagementClient(opts ClientOptions) *managementClient {
	return &managementClient{
		allowBasicAuth: opts.AllowBasicAuth,
		baseURL:        buildBaseURL(opts.Host, opts.UseTLS),
		username:       opts.Username,
		password:       opts.Password,
		httpClient:     buildHTTPClient(opts),
	}
}

func buildHTTPClient(opts ClientOptions) *http.Client {
	if opts.HTTPClient != nil {
		return opts.HTTPClient
	}
	transport := &http.Transport{}
	if opts.UseTLS {
		transport.TLSClientConfig = &tls.Config{RootCAs: opts.RootCAs, InsecureSkipVerify: opts.InsecureSkipVerify && opts.RootCAs == nil}
	}
	// Management credentials and join tokens are scoped to the requested endpoint.
	return &http.Client{Timeout: 15 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func buildBaseURL(host string, useTLS bool) string {
	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "8002")
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

func (c *managementClient) ListHostsStatus(ctx context.Context) ([]HostStatus, error) {
	query := url.Values{}
	query.Set("view", "status")
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/hosts", query, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}

	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}

	items := extractHostItems(payload)
	totalOffline, hasTotalOffline := extractTotalHostsOffline(payload)
	hosts := make([]HostStatus, 0, len(items))
	for i, item := range items {
		name := firstString(item, "nameref", "host-name", "name")
		if name == "" {
			name = fmt.Sprintf("host-%d", i)
		}
		status := strings.ToLower(firstString(item, "status", "host-status"))
		version := firstString(item, "version", "product-version")
		online := status == "online"
		if status == "" && hasTotalOffline {
			online = totalOffline == 0
		}
		hosts = append(hosts, HostStatus{
			Name:    name,
			Online:  online,
			Version: version,
		})
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no hosts returned from bootstrap")
	}

	clusterVersion := ""
	for _, host := range hosts {
		if host.Version != "" {
			clusterVersion = host.Version
			break
		}
	}
	if clusterVersion == "" {
		fetchedClusterVersion, fetchErr := c.fetchClusterVersion(ctx)
		if fetchErr != nil {
			return nil, fetchErr
		}
		clusterVersion = fetchedClusterVersion
	}
	if clusterVersion != "" {
		for i := range hosts {
			if hosts[i].Version == "" {
				hosts[i].Version = clusterVersion
			}
		}
	}

	return hosts, nil
}

func (c *managementClient) GetGroup(ctx context.Context, groupName string) (GroupInfo, error) {
	query := url.Values{}
	query.Set("format", "json")
	data, statusCode, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/groups/"+url.PathEscape(groupName), query, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return GroupInfo{}, err
	}
	if statusCode == http.StatusNotFound {
		return GroupInfo{Exists: false}, nil
	}

	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return GroupInfo{}, err
	}
	return GroupInfo{Exists: true, ForestCount: countForests(payload)}, nil
}

func (c *managementClient) GetHostGroupName(ctx context.Context, hostName string) (string, error) {
	query := url.Values{}
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/hosts/"+url.PathEscape(hostName)+"/properties", query, nil, http.StatusOK)
	if err != nil {
		return "", err
	}

	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", err
	}
	root, ok := payload.(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected host properties payload for %s", hostName)
	}

	if groupName := strings.TrimSpace(firstString(root, "group", "group-name")); groupName != "" {
		return groupName, nil
	}
	if relationGroup, ok := root["relation-group"].(map[string]any); ok {
		if groupName := strings.TrimSpace(firstString(relationGroup, "nameref", "name")); groupName != "" {
			return groupName, nil
		}
	}

	return "", fmt.Errorf("host %s did not report a group name", hostName)
}

func (c *managementClient) CreateGroup(ctx context.Context, groupName string) error {
	payload := map[string]any{"group-name": groupName}
	_, _, err := c.doJSON(ctx, http.MethodPost, "/manage/v2/groups", nil, payload, http.StatusCreated, http.StatusAccepted, http.StatusNoContent)
	return err
}

func (c *managementClient) EnableDynamicHosts(ctx context.Context, groupName string) error {
	payload := map[string]any{"allow-dynamic-hosts": true}
	_, _, err := c.doJSON(ctx, http.MethodPut, "/manage/v2/groups/"+url.PathEscape(groupName)+"/properties", nil, payload, http.StatusAccepted, http.StatusNoContent)
	return err
}

func (c *managementClient) EnableAdminAPITokenAuthentication(ctx context.Context, groupName string) error {
	payload := map[string]any{"API-token-authentication": true}
	query := url.Values{}
	query.Set("group-id", groupName)
	_, _, err := c.doJSON(ctx, http.MethodPut, "/manage/v2/servers/Admin/properties", query, payload, http.StatusAccepted, http.StatusNoContent)
	return err
}

func (c *managementClient) EnsureManageAdminUser(ctx context.Context, username, password string) error {
	query := url.Values{}
	query.Set("format", "json")
	_, statusCode, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/users/"+url.PathEscape(username), query, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return err
	}

	payload := map[string]any{
		"user-name": username,
		"password":  password,
		"role":      []string{"manage-admin"},
	}
	if statusCode == http.StatusNotFound {
		_, _, err = c.doJSON(ctx, http.MethodPost, "/manage/v2/users", nil, payload, http.StatusCreated, http.StatusAccepted, http.StatusNoContent)
		return err
	}

	_, _, err = c.doJSON(ctx, http.MethodPut, "/manage/v2/users/"+url.PathEscape(username)+"/properties", nil, payload, http.StatusAccepted, http.StatusNoContent)
	return err
}

func (c *managementClient) ResolveClusterName(ctx context.Context) (string, error) {
	if clusterName, err := c.resolveClusterNameFromClusterList(ctx); err == nil && strings.TrimSpace(clusterName) != "" {
		return clusterName, nil
	}

	query := url.Values{}
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2", query, nil, http.StatusOK)
	if err != nil {
		return "", err
	}

	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", err
	}

	clusterName := extractClusterName(payload)
	if strings.TrimSpace(clusterName) == "" {
		return "", fmt.Errorf("cluster name was not present in management response")
	}
	return clusterName, nil
}

func (c *managementClient) ResolveClusterNameCandidates(ctx context.Context) ([]string, error) {
	candidates, err := c.resolveClusterNameCandidatesFromClusterList(ctx)
	if err == nil && len(candidates) > 0 {
		return candidates, nil
	}

	clusterName, resolveErr := c.ResolveClusterName(ctx)
	if resolveErr != nil {
		return nil, resolveErr
	}

	fallback := strings.TrimSpace(clusterName)
	if fallback == "" {
		return nil, fmt.Errorf("cluster name was not present in management response")
	}

	return []string{fallback}, nil
}

func (c *managementClient) resolveClusterNameCandidatesFromClusterList(ctx context.Context) ([]string, error) {
	query := url.Values{}
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/clusters", query, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}

	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}

	candidates := extractClusterNameCandidatesFromClusterList(payload)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("cluster name was not present in cluster list response")
	}

	return candidates, nil
}

func (c *managementClient) resolveClusterNameFromClusterList(ctx context.Context) (string, error) {
	query := url.Values{}
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/clusters", query, nil, http.StatusOK)
	if err != nil {
		return "", err
	}

	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", err
	}

	clusterName := extractClusterNameFromClusterList(payload)
	if strings.TrimSpace(clusterName) == "" {
		return "", fmt.Errorf("cluster name was not present in cluster list response")
	}

	return clusterName, nil
}

func (c *managementClient) RequestDynamicHostToken(ctx context.Context, clusterName, groupName, hostFQDN, duration string) (string, error) {
	if strings.TrimSpace(duration) == "" {
		duration = "PT15M"
	}
	comment := fmt.Sprintf("operator-managed token for host %s in group %s", hostFQDN, groupName)
	query := url.Values{}
	query.Set("format", "json")
	payload := map[string]any{
		"dynamic-host-token": map[string]any{
			"group":    groupName,
			"host":     hostFQDN,
			"port":     8001,
			"duration": duration,
			"comment":  comment,
		},
	}
	data, _, err := c.doJSON(ctx, http.MethodPost, "/manage/v2/clusters/"+url.PathEscape(clusterName)+"/dynamic-host-token", query, payload, http.StatusCreated, http.StatusOK)
	if err != nil {
		return "", err
	}

	var body any
	if err := json.Unmarshal(data, &body); err != nil {
		return "", err
	}
	token := extractDynamicHostToken(body)
	if token == "" {
		return "", fmt.Errorf("dynamic host token was not present in response")
	}
	return token, nil
}

// A URL error names the init endpoint even when the transport failed before
// it could write anything. Keep that distinction through wrapping and retries.
type dynamicInitError struct {
	error
	notSent bool
}

func (e *dynamicInitError) Unwrap() error { return e.error }

// IsDynamicInitRequestError identifies a failure to build or complete the
// request. A diagnostic quoting invalid HTTP data cannot establish rejection.
func IsDynamicInitRequestError(err error) bool {
	var initErr *dynamicInitError
	return errors.As(err, &initErr)
}

func IsDynamicInitNotSent(err error) bool {
	var initErr *dynamicInitError
	if errors.As(err, &initErr) {
		return initErr.notSent
	}
	// Clients predating the dispatch marker can report a bare TLS rejection.
	return IsCertificateVerificationError(err)
}

func (c *managementClient) JoinDynamicHost(ctx context.Context, hostFQDN, podIP, token string) error {
	scheme := "http"
	if strings.HasPrefix(c.baseURL, "https://") {
		scheme = "https"
	}
	host := hostFQDN
	if parsedHost, _, err := net.SplitHostPort(hostFQDN); err == nil {
		host = parsedHost
	}
	address := host
	if podIP != "" {
		if net.ParseIP(podIP) == nil {
			return &dynamicInitError{error: fmt.Errorf("invalid dynamic host Pod IP %q", podIP), notSent: true}
		}
		address = podIP
	}
	joinURL := fmt.Sprintf("%s://%s/admin/v1/init", scheme, net.JoinHostPort(address, "8001"))
	body := fmt.Sprintf("<init xmlns=\"http://marklogic.com/manage\"><dynamic-host-token>%s</dynamic-host-token></init>", token)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, joinURL, strings.NewReader(body))
	if err != nil {
		return &dynamicInitError{error: err, notSent: true}
	}
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("Accept", "application/xml")

	httpClient := c.httpClient
	if podIP != "" {
		req.Host = net.JoinHostPort(host, "8001")
		pinnedClient := *httpClient
		// Pin the connection to the observed Pod IP while authenticating its DNS identity.
		if tr, ok := httpClient.Transport.(*http.Transport); ok && scheme == "https" && tr.TLSClientConfig != nil && !tr.TLSClientConfig.InsecureSkipVerify {
			pinned := tr.Clone()
			pinned.TLSClientConfig.ServerName = host
			pinnedClient.Transport = pinned
			defer pinned.CloseIdleConnections()
		}
		pinnedClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		httpClient = &pinnedClient
	}
	// The standard transport acquires a connection (including TLS) before
	// writing the request. Keep GotConn sticky across transparent retries.
	// A partial write, a reused connection or an untraced transport cannot
	// prove the POST was never sent.
	var acquiring, connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { acquiring.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	sent := func(err error) error {
		if err == nil {
			return nil
		}
		return &dynamicInitError{error: fmt.Errorf("dynamic host init POST /admin/v1/init: %w", err)}
	}
	if err := ctx.Err(); err != nil {
		return &dynamicInitError{error: err, notSent: true}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		err = certificateDiagnosis(host, err)
		if acquiring.Load() && !connected.Load() {
			return &dynamicInitError{error: err, notSent: true}
		}
		return sent(err)
	}

	respBody, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return sent(errors.Join(readErr, closeErr))
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return sent(closeErr)
	}

	return errors.Join(
		fmt.Errorf("dynamic host init POST /admin/v1/init returned status %d: %s", resp.StatusCode, string(respBody)),
		closeErr,
	)
}

func (c *managementClient) ListGroupHosts(ctx context.Context, groupName string) ([]GroupHost, error) {
	query := url.Values{}
	query.Set("group-id", groupName)
	query.Set("view", "status")
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/hosts", query, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}

	var payload any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("unexpected extra JSON value in group hosts response")
		}
		return nil, err
	}
	items := extractHostItems(payload)
	hosts := make([]GroupHost, 0, len(items))
	for _, item := range items {
		name := firstString(item, "nameref", "host-name", "name")
		if name == "" {
			continue
		}
		status := strings.ToLower(firstString(item, "status", "host-status"))
		hosts = append(hosts, GroupHost{
			Name:   name,
			HostID: firstString(item, "id", "idref", "host-id"),
			Online: status == "online",
		})
	}
	return hosts, nil
}

func (c *managementClient) RemoveDynamicHost(ctx context.Context, clusterName, hostID string) error {
	if strings.TrimSpace(clusterName) == "" {
		return fmt.Errorf("cluster name is required for dynamic host removal")
	}
	if strings.TrimSpace(hostID) == "" {
		return fmt.Errorf("host ID is required for dynamic host removal")
	}
	body := fmt.Sprintf("<dynamic-hosts><dynamic-host>%s</dynamic-host></dynamic-hosts>", escapeXMLText(hostID))
	_, _, err := c.doXML(ctx, http.MethodDelete, "/manage/v2/clusters/"+url.PathEscape(clusterName)+"/dynamic-hosts", nil, body, http.StatusAccepted, http.StatusNoContent, http.StatusOK)
	return err
}

// ImportCertificateAuthority inserts a PEM-encoded certificate authority into the Security database.
func (c *managementClient) ImportCertificateAuthority(ctx context.Context, authorityPEM string) error {
	if strings.TrimSpace(authorityPEM) == "" {
		return fmt.Errorf("certificate authority PEM is required")
	}
	_, _, err := c.doPlainText(ctx, http.MethodPost, "/manage/v2/certificate-authorities", nil, authorityPEM, http.StatusCreated)
	return err
}

func (c *managementClient) EnsureOAuthExternalSecurity(ctx context.Context, config OAuthExternalSecurityConfig) error {
	payload, err := BuildOAuthExternalSecurityPayload(config)
	if err != nil {
		return err
	}

	query := url.Values{}
	query.Set("format", "json")
	_, statusCode, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/external-security/"+url.PathEscape(config.Name), query, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return err
	}
	if statusCode == http.StatusNotFound {
		_, _, err = c.doJSON(ctx, http.MethodPost, "/manage/v2/external-security", nil, payload, http.StatusCreated)
		return err
	}

	_, _, err = c.doJSON(ctx, http.MethodPut, "/manage/v2/external-security/"+url.PathEscape(config.Name)+"/properties", nil, payload, http.StatusNoContent)
	return err
}

func (c *managementClient) EnsureOAuthAppServer(ctx context.Context, config OAuthAppServerConfig) error {
	if err := validateOAuthAppServerConfig(config); err != nil {
		return err
	}
	query := url.Values{}
	query.Set("group-id", config.Group)
	query.Set("format", "json")
	_, statusCode, err := c.doJSON(ctx, http.MethodGet, "/manage/v2/servers/"+url.PathEscape(config.Name), query, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return err
	}

	payload := BuildOAuthAppServerPayload(config)
	if statusCode == http.StatusNotFound {
		query.Set("server-type", "http")
		_, _, err = c.doJSON(ctx, http.MethodPost, "/manage/v2/servers", query, payload, http.StatusCreated, http.StatusAccepted)
		return err
	}

	_, _, err = c.doJSON(ctx, http.MethodPut, "/manage/v2/servers/"+url.PathEscape(config.Name)+"/properties", query, payload, http.StatusAccepted, http.StatusNoContent)
	return err
}

// BuildOAuthExternalSecurityPayload returns the Management API representation for an OAuth external security configuration.
func BuildOAuthExternalSecurityPayload(config OAuthExternalSecurityConfig) (map[string]any, error) {
	if err := validateOAuthExternalSecurityConfig(config); err != nil {
		return nil, err
	}

	oauthServer := map[string]string{
		"oauth-flow-type":          config.FlowType,
		"oauth-vendor":             config.Vendor,
		"oauth-client-id":          config.ClientID,
		"oauth-token-type":         config.TokenType,
		"oauth-username-attribute": config.UsernameAttribute,
		"oauth-role-attribute":     config.RoleAttribute,
		"oauth-jwt-alg":            config.JWTAlgorithm,
		"oauth-jwks-uri":           config.JWKSURI,
	}
	for field, value := range map[string]string{
		"oauth-authorization-server-uri": config.AuthorizationServerURI,
		"oauth-token-server-uri":         config.TokenServerURI,
		"oauth-client-secret":            config.ClientSecret,
		"oauth-redirect-uri":             config.RedirectURI,
		"oauth-jwt-issuer-uri":           config.JWTIssuerURI,
	} {
		if strings.TrimSpace(value) != "" {
			oauthServer[field] = value
		}
	}

	return map[string]any{
		"external-security-name": config.Name,
		"authentication":         config.Authentication,
		"authorization":          config.Authorization,
		"cache-timeout":          config.CacheTimeout,
		"oauth-server":           oauthServer,
	}, nil
}

func validateOAuthExternalSecurityConfig(config OAuthExternalSecurityConfig) error {
	for field, value := range map[string]string{
		"name":                     config.Name,
		"authentication":           config.Authentication,
		"authorization":            config.Authorization,
		"OAuth flow type":          config.FlowType,
		"OAuth vendor":             config.Vendor,
		"OAuth client ID":          config.ClientID,
		"OAuth token type":         config.TokenType,
		"OAuth username attribute": config.UsernameAttribute,
		"OAuth role attribute":     config.RoleAttribute,
		"OAuth JWT algorithm":      config.JWTAlgorithm,
		"OAuth JWKS URI":           config.JWKSURI,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", field)
		}
	}
	if config.CacheTimeout <= 0 {
		return errors.New("OAuth cache timeout must be greater than zero")
	}
	return nil
}

// BuildOAuthAppServerPayload returns the Management API representation for an OAuth-protected HTTP App Server.
func BuildOAuthAppServerPayload(config OAuthAppServerConfig) map[string]any {
	return map[string]any{
		"server-name":              config.Name,
		"root":                     config.Root,
		"port":                     config.Port,
		"content-database":         config.ContentDatabase,
		"authentication":           "oauth",
		"internal-security":        false,
		"external-security":        config.ExternalSecurityName,
		"ssl-certificate-template": config.TLSCertificateTemplate,
	}
}

func validateOAuthAppServerConfig(config OAuthAppServerConfig) error {
	for field, value := range map[string]string{
		"name":                     config.Name,
		"group":                    config.Group,
		"root":                     config.Root,
		"content database":         config.ContentDatabase,
		"external security":        config.ExternalSecurityName,
		"TLS certificate template": config.TLSCertificateTemplate,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("OAuth App Server %s is required", field)
		}
	}
	if config.Port < 1 || config.Port > 65535 {
		return errors.New("OAuth App Server port must be between 1 and 65535")
	}
	return nil
}

func (c *managementClient) fetchClusterVersion(ctx context.Context) (string, error) {
	query := url.Values{}
	query.Set("format", "json")
	data, _, err := c.doJSON(ctx, http.MethodGet, "/manage/v2", query, nil, http.StatusOK)
	if err != nil {
		return "", err
	}
	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", err
	}
	if root, ok := payload.(map[string]any); ok {
		if version := firstString(root, "version", "product-version"); version != "" {
			return version, nil
		}
	}
	return findFirstStringByKeys(payload, "version", "product-version"), nil
}

func (c *managementClient) doJSON(ctx context.Context, method, path string, query url.Values, body any, expectedStatus ...int) (data []byte, statusCode int, err error) {
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint = endpoint + "?" + query.Encode()
	}

	var bodyBytes []byte
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		bodyBytes = payload
	}

	headers := map[string]string{"Accept": "application/json"}
	if body != nil {
		headers["Content-Type"] = "application/json"
	}

	resp, err := c.doRequestWithAuth(ctx, method, endpoint, headers, bodyBytes)
	if err != nil {
		return nil, 0, err
	}

	data, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, resp.StatusCode, errors.Join(readErr, closeErr)
	}

	for _, code := range expectedStatus {
		if resp.StatusCode == code {
			return data, resp.StatusCode, closeErr
		}
	}
	return data, resp.StatusCode, errors.Join(
		fmt.Errorf("management api %s %s returned status %d: %s", method, path, resp.StatusCode, string(data)),
		closeErr,
	)
}

func (c *managementClient) doXML(ctx context.Context, method, path string, query url.Values, body string, expectedStatus ...int) (data []byte, statusCode int, err error) {
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint = endpoint + "?" + query.Encode()
	}

	var bodyBytes []byte
	if strings.TrimSpace(body) != "" {
		bodyBytes = []byte(body)
	}

	headers := map[string]string{"Accept": "application/xml"}
	if len(bodyBytes) > 0 {
		headers["Content-Type"] = "application/xml"
	}

	resp, err := c.doRequestWithAuth(ctx, method, endpoint, headers, bodyBytes)
	if err != nil {
		return nil, 0, err
	}

	data, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, resp.StatusCode, errors.Join(readErr, closeErr)
	}

	for _, code := range expectedStatus {
		if resp.StatusCode == code {
			return data, resp.StatusCode, closeErr
		}
	}
	return data, resp.StatusCode, errors.Join(
		fmt.Errorf("management api %s %s returned status %d: %s", method, path, resp.StatusCode, string(data)),
		closeErr,
	)
}

func (c *managementClient) doPlainText(ctx context.Context, method, path string, query url.Values, body string, expectedStatus ...int) (data []byte, statusCode int, err error) {
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint = endpoint + "?" + query.Encode()
	}

	headers := map[string]string{"Content-Type": "text/plain"}
	resp, err := c.doRequestWithAuth(ctx, method, endpoint, headers, []byte(body))
	if err != nil {
		return nil, 0, err
	}

	data, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, resp.StatusCode, errors.Join(readErr, closeErr)
	}
	for _, code := range expectedStatus {
		if resp.StatusCode == code {
			return data, resp.StatusCode, closeErr
		}
	}
	return data, resp.StatusCode, errors.Join(
		fmt.Errorf("management api %s %s returned status %d: %s", method, path, resp.StatusCode, string(data)),
		closeErr,
	)
}

// IsCertificateVerificationError identifies a rejected TLS handshake even
// when net/http wraps it in a URL error containing the init endpoint.
func IsCertificateVerificationError(err error) bool {
	var verification *tls.CertificateVerificationError
	return errors.As(err, &verification)
}

func certificateDiagnosis(host string, err error) error {
	if !IsCertificateVerificationError(err) {
		return err
	}
	return fmt.Errorf("TLS verification failed for %s (check the CA chain and certificate DNS SAN): %w", host, err)
}

func (c *managementClient) doRequestWithAuth(ctx context.Context, method, endpoint string, headers map[string]string, body []byte) (*http.Response, error) {
	req, err := newRequest(ctx, method, endpoint, headers, body)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, certificateDiagnosis(req.URL.Hostname(), err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}

	digestHeader := ""
	basicOffered := false
	for _, field := range resp.Header.Values("WWW-Authenticate") {
		for _, challenge := range splitAuthChallenges(field) {
			digestHeader = buildDigestAuthorizationHeader(challenge, method, req.URL.RequestURI(), c.username, c.password)
			if digestHeader != "" {
				break
			}
			scheme := strings.Fields(challenge)
			if len(scheme) > 0 && strings.EqualFold(scheme[0], "Basic") {
				basicOffered = true
			}
		}
		if digestHeader != "" {
			break
		}
	}
	if digestHeader == "" && (!basicOffered || !c.allowBasicAuth) {
		return resp, nil
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		return nil, closeErr
	}

	authReq, err := newRequest(ctx, method, endpoint, headers, body)
	if err != nil {
		return nil, err
	}
	if digestHeader != "" {
		authReq.Header.Set("Authorization", digestHeader)
	} else {
		authReq.SetBasicAuth(c.username, c.password)
	}
	resp, err = c.httpClient.Do(authReq)
	return resp, certificateDiagnosis(authReq.URL.Hostname(), err)
}

// Commas separate both challenges and their parameters; only a token not followed
// by '=' starts a new challenge.
func splitAuthChallenges(field string) []string {
	parts, ok := splitAuthCommaList(field)
	if !ok {
		return nil
	}
	var challenges []string
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		end := 0
		for end < len(part) && isAuthTokenChar(part[end]) {
			end++
		}
		if end == 0 {
			return nil
		}
		rest := strings.TrimLeft(part[end:], " \t")
		if strings.HasPrefix(rest, "=") {
			if len(challenges) == 0 {
				return nil
			}
			challenges[len(challenges)-1] += ", " + part
			continue
		}
		if end < len(part) && part[end] != ' ' && part[end] != '\t' {
			return nil
		}
		challenges = append(challenges, part)
	}
	return challenges
}

func isAuthTokenChar(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
		strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))
}

func splitAuthCommaList(value string) ([]string, bool) {
	var parts []string
	start := 0
	quoted, escaped := false, false
	for i := 0; i < len(value); i++ {
		switch {
		case escaped:
			escaped = false
		case quoted && value[i] == '\\':
			escaped = true
		case value[i] == '"':
			quoted = !quoted
		case value[i] == ',' && !quoted:
			parts = append(parts, value[start:i])
			start = i + 1
		}
	}
	if quoted || escaped {
		return nil, false
	}
	return append(parts, value[start:]), true
}

func newRequest(ctx context.Context, method, endpoint string, headers map[string]string, body []byte) (*http.Request, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func buildDigestAuthorizationHeader(wwwAuthenticate, method, uri, username, password string) string {
	params := parseDigestChallenge(wwwAuthenticate)
	if params == nil {
		return ""
	}

	realm := params["realm"]
	nonce := params["nonce"]
	if realm == "" || nonce == "" {
		return ""
	}
	algorithm := strings.ToUpper(params["algorithm"])
	if algorithm == "" {
		algorithm = "MD5"
	}
	digestHash := digestHashForAlgorithm(algorithm)
	if digestHash == 0 {
		return ""
	}
	qop := chooseQOP(params["qop"])
	if _, offered := params["qop"]; offered && qop == "" {
		return ""
	}

	cnonce := randomCNonce()
	nc := "00000001"
	ha1 := digestHex(fmt.Sprintf("%s:%s:%s", username, realm, password), digestHash)
	if algorithm == "MD5-SESS" {
		ha1 = digestHex(fmt.Sprintf("%s:%s:%s", ha1, nonce, cnonce), digestHash)
	}
	if algorithm == "SHA-256-SESS" {
		ha1 = digestHex(fmt.Sprintf("%s:%s:%s", ha1, nonce, cnonce), digestHash)
	}
	ha2 := digestHex(fmt.Sprintf("%s:%s", method, uri), digestHash)

	var response string
	if qop == "" {
		response = digestHex(fmt.Sprintf("%s:%s:%s", ha1, nonce, ha2), digestHash)
	} else {
		response = digestHex(fmt.Sprintf("%s:%s:%s:%s:%s:%s", ha1, nonce, nc, cnonce, qop, ha2), digestHash)
	}

	fields := []string{
		"Digest username=" + quoteAuthValue(username),
		"realm=" + quoteAuthValue(realm),
		"nonce=" + quoteAuthValue(nonce),
		"uri=" + quoteAuthValue(uri),
		"response=" + quoteAuthValue(response),
	}
	if qop != "" {
		fields = append(fields, "qop="+qop, "nc="+nc, `cnonce="`+cnonce+`"`)
	}
	if opaque := params["opaque"]; opaque != "" {
		fields = append(fields, "opaque="+quoteAuthValue(opaque))
	}
	if algorithm != "" {
		fields = append(fields, "algorithm="+algorithm)
	}
	return strings.Join(fields, ", ")
}

func quoteAuthValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`
}

func parseDigestChallenge(header string) map[string]string {
	header = strings.TrimSpace(header)
	separator := strings.IndexAny(header, " \t")
	if separator < 0 || !strings.EqualFold(header[:separator], "digest") {
		return nil
	}
	parts, ok := splitAuthCommaList(header[separator+1:])
	if !ok {
		return nil
	}
	params := make(map[string]string, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			return nil
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if key == "" || value == "" {
			return nil
		}
		if value[0] == '"' {
			if len(value) < 2 || value[len(value)-1] != '"' {
				return nil
			}
			decoded := make([]byte, 0, len(value)-2)
			for i := 1; i < len(value)-1; i++ {
				if value[i] == '\\' {
					i++
					if i >= len(value)-1 {
						return nil
					}
				} else if value[i] == '"' {
					return nil
				}
				decoded = append(decoded, value[i])
			}
			value = string(decoded)
		}
		if _, exists := params[key]; exists {
			return nil
		}
		params[key] = value
	}
	if len(params) == 0 {
		return nil
	}
	return params
}

func chooseQOP(qop string) string {
	if qop == "" {
		return ""
	}
	for _, part := range strings.Split(strings.ToLower(qop), ",") {
		if strings.TrimSpace(part) == "auth" {
			return "auth"
		}
	}
	return ""
}

func randomCNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func digestHashForAlgorithm(algorithm string) crypto.Hash {
	switch strings.ToUpper(strings.TrimSpace(algorithm)) {
	case "MD5", "MD5-SESS":
		return crypto.MD5
	case "SHA-256", "SHA-256-SESS":
		return crypto.SHA256
	default:
		return 0
	}
}

func digestHex(value string, digestHash crypto.Hash) string {
	switch digestHash {
	case crypto.MD5:
		sum := md5.Sum([]byte(value))
		return hex.EncodeToString(sum[:])
	case crypto.SHA256:
		sum := sha256.Sum256([]byte(value))
		return hex.EncodeToString(sum[:])
	default:
		return ""
	}
}

func escapeXMLText(value string) string {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(value)); err != nil {
		return value
	}
	return buf.String()
}

func extractHostItems(payload any) []map[string]any {
	root, ok := payload.(map[string]any)
	if !ok {
		return nil
	}

	// MarkLogic can return host collections in different list envelopes depending
	// on endpoint/view combinations and server versions.
	candidates := []struct {
		topLevel string
		listKey  string
		itemKey  string
	}{
		{topLevel: "host-default-list", listKey: "list-items", itemKey: "list-item"},
		{topLevel: "host-status-list", listKey: "status-list-items", itemKey: "status-list-item"},
	}
	for _, candidate := range candidates {
		items := extractListItems(root, candidate.topLevel, candidate.listKey, candidate.itemKey)
		if len(items) > 0 {
			return items
		}
	}

	return nil
}

func extractListItems(root map[string]any, topLevel, listKey, itemKey string) []map[string]any {
	top, ok := root[topLevel].(map[string]any)
	if !ok {
		return nil
	}
	list, ok := top[listKey].(map[string]any)
	if !ok {
		return nil
	}
	rawItems, ok := list[itemKey]
	if !ok {
		return nil
	}

	result := []map[string]any{}
	switch items := rawItems.(type) {
	case []any:
		for _, raw := range items {
			if entry, ok := raw.(map[string]any); ok {
				result = append(result, entry)
			}
		}
	case map[string]any:
		result = append(result, items)
	}
	return result
}

func extractTotalHostsOffline(payload any) (int, bool) {
	root, ok := payload.(map[string]any)
	if !ok {
		return 0, false
	}
	hostStatusList, ok := root["host-status-list"].(map[string]any)
	if !ok {
		return 0, false
	}

	var summary map[string]any
	if statusSummary, exists := hostStatusList["status-list-summary"].(map[string]any); exists {
		summary = statusSummary
	} else if legacySummary, exists := hostStatusList["summary"].(map[string]any); exists {
		summary = legacySummary
	} else {
		return 0, false
	}
	rawOffline, ok := summary["total-hosts-offline"]
	if !ok {
		return 0, false
	}

	value, ok := quantityValueAsInt(rawOffline)
	if !ok {
		return 0, false
	}
	return value, true
}

func quantityValueAsInt(value any) (int, bool) {
	if floatValue, ok := value.(float64); ok {
		return int(floatValue), true
	}
	if intValue, ok := value.(int); ok {
		return intValue, true
	}
	valueMap, ok := value.(map[string]any)
	if !ok {
		return 0, false
	}
	raw, exists := valueMap["value"]
	if !exists {
		return 0, false
	}
	if floatValue, ok := raw.(float64); ok {
		return int(floatValue), true
	}
	if intValue, ok := raw.(int); ok {
		return intValue, true
	}
	return 0, false
}

func countForests(payload any) int {
	forestNodes := 0
	walkAny(payload, func(m map[string]any) {
		for key, value := range m {
			if key != "forest" {
				continue
			}
			switch v := value.(type) {
			case []any:
				forestNodes += len(v)
			case map[string]any:
				forestNodes++
			case string:
				if v != "" {
					forestNodes++
				}
			}
		}
	})
	return forestNodes
}

func walkAny(payload any, fn func(map[string]any)) {
	switch current := payload.(type) {
	case map[string]any:
		fn(current)
		for _, value := range current {
			walkAny(value, fn)
		}
	case []any:
		for _, value := range current {
			walkAny(value, fn)
		}
	}
}

func firstString(data map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := data[key]; ok {
			if converted := toString(value); converted != "" {
				return converted
			}
		}
	}
	return ""
}

func toString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return fmt.Sprintf("%g", v)
	case bool:
		if v {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

func extractDynamicHostToken(payload any) string {
	root, ok := payload.(map[string]any)
	if ok {
		if tokenValue, exists := root["dynamic-host-token"]; exists {
			switch t := tokenValue.(type) {
			case string:
				return t
			case map[string]any:
				if token := firstString(t, "token", "dynamic-host-token", "value"); token != "" {
					return token
				}
			}
		}
	}

	if token := findFirstStringByKeys(payload, "token", "dynamic-host-token"); token != "" {
		return token
	}
	return ""
}

func extractClusterName(payload any) string {
	root, ok := payload.(map[string]any)
	if !ok {
		return ""
	}

	if clusterName := strings.TrimSpace(firstString(root, "cluster-name", "cluster", "name", "nameref")); clusterName != "" {
		return clusterName
	}

	if localCluster, ok := root["local-cluster"].(map[string]any); ok {
		if clusterName := strings.TrimSpace(firstString(localCluster, "cluster-name", "name", "nameref")); clusterName != "" {
			return clusterName
		}
	}

	return findClusterNameByVersionEnvelope(root)
}

func extractClusterNameFromClusterList(payload any) string {
	root, ok := payload.(map[string]any)
	if !ok {
		return ""
	}

	if clusterName := strings.TrimSpace(firstString(root, "cluster-name")); clusterName != "" {
		return clusterName
	}

	for _, listKey := range []string{"cluster-default-list", "cluster-list"} {
		if listEnvelope, ok := root[listKey].(map[string]any); ok {
			if clusterName := extractClusterNameFromListEnvelope(listEnvelope); clusterName != "" {
				return clusterName
			}
		}
	}

	if clusterName := extractClusterNameFromListEnvelope(root); clusterName != "" {
		return clusterName
	}

	return ""
}

func extractClusterNameFromListEnvelope(envelope map[string]any) string {
	for _, containerKey := range []string{"list-items", "cluster-items", "clusters", "items"} {
		if container, ok := envelope[containerKey]; ok {
			if clusterName := extractClusterNameFromListItems(container); clusterName != "" {
				return clusterName
			}
		}
	}

	if clusterName := extractClusterNameFromListItems(envelope); clusterName != "" {
		return clusterName
	}

	return ""
}

func extractClusterNameFromListItems(node any) string {
	switch current := node.(type) {
	case map[string]any:
		for _, itemKey := range []string{"list-item", "cluster-item"} {
			if item, ok := current[itemKey]; ok {
				if clusterName := extractClusterNameFromListItems(item); clusterName != "" {
					return clusterName
				}
			}
		}

		if clusterName := strings.TrimSpace(firstString(current, "cluster-name", "idref", "nameref")); clusterName != "" {
			return clusterName
		}

		for _, value := range current {
			if clusterName := extractClusterNameFromListItems(value); clusterName != "" {
				return clusterName
			}
		}
	case []any:
		for _, value := range current {
			if clusterName := extractClusterNameFromListItems(value); clusterName != "" {
				return clusterName
			}
		}
	}

	return ""
}

func extractClusterNameCandidatesFromClusterList(payload any) []string {
	root, ok := payload.(map[string]any)
	if !ok {
		return nil
	}

	candidates := make([]string, 0, 4)
	seen := make(map[string]struct{})

	for _, key := range []string{"cluster-name", "idref", "nameref", "name", "cluster"} {
		if value, exists := root[key]; exists {
			candidates = appendUniqueClusterNameCandidate(candidates, seen, toString(value))
		}
	}

	for _, listKey := range []string{"cluster-default-list", "cluster-list"} {
		if listEnvelope, ok := root[listKey].(map[string]any); ok {
			candidates = collectClusterNameCandidatesFromListItems(listEnvelope, candidates, seen)
		}
	}

	candidates = collectClusterNameCandidatesFromListItems(root, candidates, seen)

	for key, value := range root {
		child, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "errorResponse") {
			continue
		}
		_, hasVersion := child["version"]
		_, hasEffectiveVersion := child["effective-version"]
		if hasVersion || hasEffectiveVersion {
			// "name" is the actual MarkLogic cluster name in the version envelope
			// (e.g. GET /manage/v2 returns {"local-cluster-default":{"name":"...-cluster",...}}).
			// Prefer it over the API-format envelope key.
			if innerName := strings.TrimSpace(firstString(child, "cluster-name", "nameref", "name")); innerName != "" {
				candidates = appendUniqueClusterNameCandidate(candidates, seen, innerName)
			}
			candidates = appendUniqueClusterNameCandidate(candidates, seen, key)
		}
	}

	return candidates
}

func appendUniqueClusterNameCandidate(candidates []string, seen map[string]struct{}, value string) []string {
	candidate := strings.TrimSpace(value)
	if candidate == "" {
		return candidates
	}
	if _, exists := seen[candidate]; exists {
		return candidates
	}
	seen[candidate] = struct{}{}
	return append(candidates, candidate)
}

func collectClusterNameCandidatesFromListItems(node any, candidates []string, seen map[string]struct{}) []string {
	switch current := node.(type) {
	case map[string]any:
		for _, itemKey := range []string{"list-item", "cluster-item"} {
			if item, ok := current[itemKey]; ok {
				candidates = collectClusterNameCandidatesFromListItems(item, candidates, seen)
			}
		}

		for _, key := range []string{"cluster-name", "idref", "nameref"} {
			if value, exists := current[key]; exists {
				candidates = appendUniqueClusterNameCandidate(candidates, seen, toString(value))
			}
		}

		for _, value := range current {
			candidates = collectClusterNameCandidatesFromListItems(value, candidates, seen)
		}
	case []any:
		for _, value := range current {
			candidates = collectClusterNameCandidatesFromListItems(value, candidates, seen)
		}
	}

	return candidates
}

func findClusterNameByVersionEnvelope(node map[string]any) string {
	for key, value := range node {
		child, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "errorResponse") {
			continue
		}
		_, hasVersion := child["version"]
		_, hasEffectiveVersion := child["effective-version"]
		if hasVersion || hasEffectiveVersion {
			// "name" is the actual MarkLogic cluster name in the version envelope
			// (e.g. GET /manage/v2 returns {"local-cluster-default":{"name":"...-cluster",...}}).
			// Prefer it over the API-format envelope key.
			if innerName := strings.TrimSpace(firstString(child, "cluster-name", "nameref", "name")); innerName != "" {
				return innerName
			}
			return key
		}
	}

	for _, value := range node {
		child, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if found := findClusterNameByVersionEnvelope(child); found != "" {
			return found
		}
	}

	return ""
}

func findFirstStringByKeys(payload any, keys ...string) string {
	switch current := payload.(type) {
	case map[string]any:
		for _, key := range keys {
			if value, ok := current[key]; ok {
				if str := toString(value); str != "" {
					return str
				}
			}
		}
		for _, value := range current {
			if found := findFirstStringByKeys(value, keys...); found != "" {
				return found
			}
		}
	case []any:
		for _, value := range current {
			if found := findFirstStringByKeys(value, keys...); found != "" {
				return found
			}
		}
	}
	return ""
}
