// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type closeErrorReadCloser struct {
	io.Reader
	err error
}

func TestListGroupHostsPreservesHostIDPrecision(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manage/v2/hosts" || r.URL.Query().Get("group-id") != "enode" {
			t.Errorf("unexpected request URL: %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"host-status-list":{"status-list-items":{"status-list-item":[{"nameref":"numeric","idref":18446744073709551615},{"nameref":"string","idref":"18446744073709551614"}]}}}`)
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
	hosts, err := client.ListGroupHosts(context.Background(), "enode")
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 || hosts[0].HostID != "18446744073709551615" || hosts[1].HostID != "18446744073709551614" {
		t.Fatalf("unexpected hosts: %+v", hosts)
	}
}

func TestListGroupHostsRejectsTrailingJSON(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"host-status-list":{}} {}`)
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
	if _, err := client.ListGroupHosts(context.Background(), "enode"); err == nil {
		t.Fatal("expected invalid JSON response to fail")
	}
}

func TestListHostRequestCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		status  int
		want    uint64
		wantErr bool
	}{
		{
			name: "empty complete list",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":0}},"list-items":{"list-count":{"value":0}}}}`,
		},
		{
			name: "nonempty complete list",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":2}},"list-items":{"list-count":{"value":2},"list-item":[{},{}]}}}`,
			want: 2,
		},
		{
			name: "missing summary",
			body: `{"request-default-list":{"list-items":{"list-count":{"value":0}}}}`, wantErr: true,
		},
		{
			name: "missing count",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":0}},"list-items":{}}}`, wantErr: true,
		},
		{
			name: "paged listing counts the summary total",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":16}},"list-items":{"list-count":{"value":2},"list-item":[{},{}]}}}`,
			want: 16,
		},
		{
			name: "single item object",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":1}},"list-items":{"list-count":{"value":1},"list-item":{}}}}`,
			want: 1,
		},
		{
			name: "listing larger than total",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":1}},"list-items":{"list-count":{"value":2},"list-item":[{},{}]}}}`, wantErr: true,
		},
		{
			name: "missing item",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":1}},"list-items":{"list-count":{"value":1}}}}`, wantErr: true,
		},
		{
			name: "invalid count",
			body: `{"request-default-list":{"list-summary":{"total-requests":{"value":-1}},"list-items":{"list-count":{"value":0}}}}`, wantErr: true,
		},
		{
			name: "malformed response",
			body: `{"secret-query":`, wantErr: true,
		},
		{
			name: "server error",
			body: `secret-query`, status: http.StatusServiceUnavailable, wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Path != "/manage/v2/requests" ||
					query.Get("group-id") != "group & name" || query.Get("host-id") != "18446744073709551615" || query.Get("format") != "json" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if tt.status != 0 {
					w.WriteHeader(tt.status)
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
			count, err := client.ListHostRequestCount(context.Background(), "group & name", "18446744073709551615")
			if (err != nil) != tt.wantErr || (!tt.wantErr && count != tt.want) {
				t.Fatalf("count = %d, error = %v; want count %d, error %v", count, err, tt.want, tt.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "secret-query") {
				t.Fatal("error must not contain response content")
			}
		})
	}
}

func TestListHostRequestCountRequiresTarget(t *testing.T) {
	t.Parallel()
	client := &managementClient{}
	for _, target := range [][2]string{{"", "1"}, {"group", ""}, {"  ", "1"}} {
		if _, err := client.ListHostRequestCount(context.Background(), target[0], target[1]); err == nil {
			t.Fatalf("expected error for target %q", target)
		}
	}
}

func (body closeErrorReadCloser) Close() error {
	return body.err
}

func TestJoinDynamicHostPreservesHTTPAndCloseErrors(t *testing.T) {
	t.Parallel()

	closeErr := errors.New("close response body")
	client := &managementClient{
		baseURL: "http://management.example.test",
		httpClient: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Body:       closeErrorReadCloser{Reader: strings.NewReader("invalid dynamic host token"), err: closeErr},
				Header:     make(http.Header),
			}, nil
		})},
	}

	err := client.JoinDynamicHost(context.Background(), "node-1.example.test", "token")
	if err == nil {
		t.Fatal("expected JoinDynamicHost to return an error")
	}
	if !strings.Contains(err.Error(), "returned status 400: invalid dynamic host token") {
		t.Fatalf("expected HTTP status error, got %v", err)
	}
	if !errors.Is(err, closeErr) {
		t.Fatalf("expected joined close error, got %v", err)
	}
}

func TestResponseHelpersPreserveHTTPAndCloseErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		call func(*managementClient) ([]byte, int, error)
	}{
		{
			name: "JSON",
			call: func(client *managementClient) ([]byte, int, error) {
				return client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK)
			},
		},
		{
			name: "XML",
			call: func(client *managementClient) ([]byte, int, error) {
				return client.doXML(context.Background(), http.MethodGet, "/manage/v2", nil, "", http.StatusOK)
			},
		},
		{
			name: "PlainText",
			call: func(client *managementClient) ([]byte, int, error) {
				return client.doPlainText(context.Background(), http.MethodPost, "/manage/v2/certificate-authorities", nil, "", http.StatusCreated)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			closeErr := errors.New("close response body")
			client := &managementClient{
				baseURL: "http://management.example.test",
				httpClient: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       closeErrorReadCloser{Reader: strings.NewReader("management failure"), err: closeErr},
						Header:     make(http.Header),
					}, nil
				})},
			}

			_, statusCode, err := test.call(client)
			if statusCode != http.StatusInternalServerError {
				t.Fatalf("status code = %d, want %d", statusCode, http.StatusInternalServerError)
			}
			if err == nil {
				t.Fatal("expected response helper to return an error")
			}
			if !strings.Contains(err.Error(), "returned status 500: management failure") {
				t.Fatalf("expected HTTP status error, got %v", err)
			}
			if !errors.Is(err, closeErr) {
				t.Fatalf("expected joined close error, got %v", err)
			}
		})
	}
}

func TestRemoveDynamicHostUsesXMLBodyContract(t *testing.T) {
	t.Parallel()

	var gotMethod string
	var gotRequestURI string
	var gotContentType string
	var gotAccept string
	var gotBody string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		gotMethod = r.Method
		gotRequestURI = r.RequestURI
		gotContentType = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		gotBody = string(data)

		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	err := client.RemoveDynamicHost(context.Background(), "cluster one", "host-1")
	if err != nil {
		t.Fatalf("RemoveDynamicHost returned error: %v", err)
	}

	if gotMethod != http.MethodDelete {
		t.Fatalf("expected method DELETE, got %s", gotMethod)
	}
	if gotRequestURI != "/manage/v2/clusters/cluster%20one/dynamic-hosts" {
		t.Fatalf("expected request URI /manage/v2/clusters/cluster%%20one/dynamic-hosts, got %s", gotRequestURI)
	}
	if strings.Contains(gotRequestURI, "?") {
		t.Fatalf("expected no query string in remove request, got %s", gotRequestURI)
	}
	if gotContentType != "application/xml" {
		t.Fatalf("expected Content-Type application/xml, got %s", gotContentType)
	}
	if gotAccept != "application/xml" {
		t.Fatalf("expected Accept application/xml, got %s", gotAccept)
	}

	expectedBody := "<dynamic-hosts><dynamic-host>host-1</dynamic-host></dynamic-hosts>"
	if gotBody != expectedBody {
		t.Fatalf("expected body %q, got %q", expectedBody, gotBody)
	}
}

func TestImportCertificateAuthorityUsesPlainTextPEMContract(t *testing.T) {
	t.Parallel()

	const authorityPEM = "-----BEGIN CERTIFICATE-----\ntrusted-test-ca\n-----END CERTIFICATE-----\n"
	var gotMethod string
	var gotRequestURI string
	var gotContentType string
	var gotBody string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		gotMethod = r.Method
		gotRequestURI = r.RequestURI
		gotContentType = r.Header.Get("Content-Type")
		gotBody = string(body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}
	if err := client.ImportCertificateAuthority(context.Background(), authorityPEM); err != nil {
		t.Fatalf("ImportCertificateAuthority returned error: %v", err)
	}
	if gotMethod != http.MethodPost || gotRequestURI != "/manage/v2/certificate-authorities" {
		t.Fatalf("request = %s %s, want POST /manage/v2/certificate-authorities", gotMethod, gotRequestURI)
	}
	if gotContentType != "text/plain" {
		t.Fatalf("Content-Type = %q, want text/plain", gotContentType)
	}
	if gotBody != authorityPEM {
		t.Fatalf("request body = %q, want %q", gotBody, authorityPEM)
	}
}

func TestRemoveDynamicHostEscapesXMLBodyText(t *testing.T) {
	t.Parallel()

	hostID := `a&b<c>d"e'f`
	var gotBody string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		gotBody = string(data)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	err := client.RemoveDynamicHost(context.Background(), "cluster", hostID)
	if err != nil {
		t.Fatalf("RemoveDynamicHost returned error: %v", err)
	}

	expectedBody := "<dynamic-hosts><dynamic-host>a&amp;b&lt;c&gt;d&#34;e&#39;f</dynamic-host></dynamic-hosts>"
	if gotBody != expectedBody {
		t.Fatalf("expected escaped body %q, got %q", expectedBody, gotBody)
	}
}

func TestRemoveDynamicHostReturnsAPIError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	err := client.RemoveDynamicHost(context.Background(), "cluster", "host-1")
	if err == nil {
		t.Fatal("expected error for non-success status")
	}
	if !strings.Contains(err.Error(), "returned status 400") {
		t.Fatalf("expected status detail in error, got %v", err)
	}
}

func TestEnsureOAuthExternalSecurityCreatesConfiguration(t *testing.T) {
	t.Parallel()

	var gotBody map[string]any
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.RequestURI)
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPost:
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}
	config := OAuthExternalSecurityConfig{
		Name:              "oauth security",
		Authentication:    "oauth",
		Authorization:     "internal",
		CacheTimeout:      300,
		FlowType:          "Resource server",
		Vendor:            "Other",
		ClientID:          "marklogic-oauth-client",
		TokenType:         "JSON Web Tokens",
		UsernameAttribute: "preferred_username",
		RoleAttribute:     "roles",
		JWTIssuerURI:      "https://keycloak.example.test/realms/marklogic-oauth",
		JWTAlgorithm:      "RS256",
		JWKSURI:           "https://keycloak.example.test/certs",
	}

	if err := client.EnsureOAuthExternalSecurity(context.Background(), config); err != nil {
		t.Fatalf("EnsureOAuthExternalSecurity returned error: %v", err)
	}

	if got := strings.Join(requests, ", "); got != "GET /manage/v2/external-security/oauth%20security?format=json, POST /manage/v2/external-security" {
		t.Fatalf("unexpected requests: %s", got)
	}
	if gotBody["external-security-name"] != config.Name {
		t.Fatalf("external-security-name = %v, want %q", gotBody["external-security-name"], config.Name)
	}
	if gotBody["cache-timeout"] != float64(config.CacheTimeout) {
		t.Fatalf("cache-timeout = %v, want %d", gotBody["cache-timeout"], config.CacheTimeout)
	}
	oauthServer, ok := gotBody["oauth-server"].(map[string]any)
	if !ok {
		t.Fatalf("oauth-server = %#v, want object", gotBody["oauth-server"])
	}
	if _, found := oauthServer["oauth-authorization-server-uri"]; found {
		t.Fatalf("resource-server payload must omit authorization endpoint: %#v", oauthServer)
	}
	if _, found := oauthServer["oauth-token-server-uri"]; found {
		t.Fatalf("resource-server payload must omit token endpoint: %#v", oauthServer)
	}
	if _, found := oauthServer["oauth-redirect-uri"]; found {
		t.Fatalf("resource-server payload must omit redirect URI: %#v", oauthServer)
	}
	if oauthServer["oauth-jwt-issuer-uri"] != config.JWTIssuerURI {
		t.Fatalf("JWT issuer URI = %v, want %q", oauthServer["oauth-jwt-issuer-uri"], config.JWTIssuerURI)
	}
	if oauthServer["oauth-jwks-uri"] != config.JWKSURI {
		t.Fatalf("JWKS URI = %v, want %q", oauthServer["oauth-jwks-uri"], config.JWKSURI)
	}
}

func TestBuildOAuthExternalSecurityPayloadRejectsMissingRequiredField(t *testing.T) {
	_, err := BuildOAuthExternalSecurityPayload(OAuthExternalSecurityConfig{
		Name:           "oauth-security",
		Authentication: "oauth",
		Authorization:  "oauth",
		CacheTimeout:   300,
	})
	if err == nil {
		t.Fatal("BuildOAuthExternalSecurityPayload accepted an incomplete configuration")
	}
	if strings.TrimSpace(err.Error()) == "" {
		t.Fatal("BuildOAuthExternalSecurityPayload returned an empty validation error")
	}
}

func TestEnsureOAuthAppServerCreatesConfiguration(t *testing.T) {
	t.Parallel()

	var gotBody map[string]any
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.RequestURI)
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPost:
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()}
	config := OAuthAppServerConfig{Name: "oauth app", Group: "Default", Root: "/", Port: 8013, ContentDatabase: "Documents", ExternalSecurityName: "keycloak-resource-server", TLSCertificateTemplate: "defaultTemplate"}
	if err := client.EnsureOAuthAppServer(context.Background(), config); err != nil {
		t.Fatalf("EnsureOAuthAppServer returned error: %v", err)
	}

	if got := strings.Join(requests, ", "); got != "GET /manage/v2/servers/oauth%20app?format=json&group-id=Default, POST /manage/v2/servers?format=json&group-id=Default&server-type=http" {
		t.Fatalf("unexpected requests: %s", got)
	}
	if gotBody["authentication"] != "oauth" || gotBody["internal-security"] != false || gotBody["external-security"] != config.ExternalSecurityName || gotBody["ssl-certificate-template"] != config.TLSCertificateTemplate {
		t.Fatalf("OAuth App Server payload = %#v", gotBody)
	}
}

func TestEnsureOAuthAppServerUpdatesExistingConfiguration(t *testing.T) {
	t.Parallel()

	var gotBody map[string]any
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.RequestURI)
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()}
	config := OAuthAppServerConfig{Name: "oauth app", Group: "Default", Root: "/", Port: 8013, ContentDatabase: "Documents", ExternalSecurityName: "keycloak-resource-server", TLSCertificateTemplate: "defaultTemplate"}
	if err := client.EnsureOAuthAppServer(context.Background(), config); err != nil {
		t.Fatalf("EnsureOAuthAppServer returned error: %v", err)
	}

	if got := strings.Join(requests, ", "); got != "GET /manage/v2/servers/oauth%20app?format=json&group-id=Default, PUT /manage/v2/servers/oauth%20app/properties?format=json&group-id=Default" {
		t.Fatalf("unexpected requests: %s", got)
	}
	if gotBody["port"] != float64(config.Port) || gotBody["external-security"] != config.ExternalSecurityName {
		t.Fatalf("OAuth App Server payload = %#v", gotBody)
	}
}

func TestDoJSONRetriesWithDigestAuthChallenge(t *testing.T) {
	t.Parallel()

	var calls int
	var authHeaders []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		if calls == 1 {
			w.Header().Set("WWW-Authenticate", `Digest realm="manage", nonce="nonce123", qop="auth", algorithm=MD5`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Digest ") {
			t.Fatalf("expected digest authorization header on retry, got %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	_, _, err := client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK)
	if err != nil {
		t.Fatalf("doJSON returned error: %v", err)
	}

	if calls != 2 {
		t.Fatalf("expected 2 calls (no-auth then digest), got %d", calls)
	}
	if len(authHeaders) != 2 {
		t.Fatalf("expected 2 auth headers, got %d", len(authHeaders))
	}
	if authHeaders[0] != "" {
		t.Fatalf("expected first request to have no Authorization header, got %q", authHeaders[0])
	}
	if !strings.HasPrefix(authHeaders[1], "Digest ") {
		t.Fatalf("expected second request to use digest auth, got %q", authHeaders[1])
	}
}

func TestDoJSONRetriesWithBasicAuthOnlyOverTLS(t *testing.T) {
	t.Parallel()

	for _, useTLS := range []bool{false, true} {
		t.Run(map[bool]string{false: "http", true: "https"}[useTLS], func(t *testing.T) {
			var calls int
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					if r.Header.Get("Authorization") != "" {
						t.Error("initial request must not include credentials")
					}
					w.Header().Set("WWW-Authenticate", `Basic realm="manage"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				username, password, ok := r.BasicAuth()
				if !ok || username != "user" || password != "password" {
					t.Error("retry did not contain expected Basic credentials")
				}
				_, _ = io.WriteString(w, `{}`)
			})
			var server *httptest.Server
			if useTLS {
				server = httptest.NewTLSServer(handler)
			} else {
				server = httptest.NewServer(handler)
			}
			defer server.Close()

			client := &managementClient{baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()}
			_, _, err := client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK)
			if useTLS {
				if err != nil || calls != 2 {
					t.Fatalf("HTTPS: calls = %d, error = %v", calls, err)
				}
			} else if err == nil || calls != 1 {
				t.Fatalf("HTTP: calls = %d, error = %v; want unauthorized without a credential retry", calls, err)
			}
		})
	}
}

func TestDoJSONRefusesBasicAuthWithoutVerifiedTLS(t *testing.T) {
	t.Parallel()

	var calls int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "" {
			t.Error("credentials sent to an unverified server")
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="manage"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, username: "user", password: "password",
		httpClient: buildHTTPClient(ClientOptions{UseTLS: true, InsecureSkipVerify: true})}
	if _, _, err := client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK); err == nil || calls != 1 {
		t.Fatalf("error = %v, calls = %d; want unauthorized without a credential retry", err, calls)
	}
}

func TestDoJSONPrefersDigestOverBasic(t *testing.T) {
	t.Parallel()

	var calls int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Add("WWW-Authenticate", `Basic realm="manage"`)
			w.Header().Add("WWW-Authenticate", `Digest realm="manage", nonce="nonce123", qop="auth", algorithm=MD5`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Digest ") {
			t.Error("expected Digest authentication on retry")
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()}
	if _, _, err := client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestDoJSONRejectsBasicAuthRedirectToHTTP(t *testing.T) {
	t.Parallel()

	var plaintextCalls int
	plaintext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plaintextCalls++
	}))
	defer plaintext.Close()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="manage"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, plaintext.URL, http.StatusFound)
	}))
	defer server.Close()

	client := &managementClient{baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()}
	_, _, err := client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK)
	if err == nil || plaintextCalls != 0 {
		t.Fatalf("error = %v, plaintext calls = %d; want rejected redirect", err, plaintextCalls)
	}
}

func TestDoJSONDoesNotSendBasicAuthToHTTPRedirector(t *testing.T) {
	t.Parallel()

	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="manage"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer secure.Close()
	var plaintextCalls int
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plaintextCalls++
		if r.Header.Get("Authorization") != "" {
			t.Error("credentials sent to HTTP redirector")
		}
		http.Redirect(w, r, secure.URL, http.StatusFound)
	}))
	defer redirector.Close()

	client := &managementClient{baseURL: redirector.URL, username: "user", password: "password", httpClient: secure.Client()}
	_, _, err := client.doJSON(context.Background(), http.MethodGet, "/manage/v2", nil, nil, http.StatusOK)
	if err == nil || plaintextCalls != 1 {
		t.Fatalf("error = %v, plaintext calls = %d; want unauthorized without a credential retry", err, plaintextCalls)
	}
}

func TestBuildDigestAuthorizationHeaderSupportsSHA256(t *testing.T) {
	t.Parallel()

	header := buildDigestAuthorizationHeader(
		`Digest realm="manage", nonce="nonce123", qop="auth", algorithm=SHA-256`,
		http.MethodGet,
		"/manage/v2",
		"user",
		"password",
	)
	if header == "" {
		t.Fatal("expected non-empty digest authorization header")
	}
	if !strings.Contains(header, "algorithm=SHA-256") {
		t.Fatalf("expected SHA-256 algorithm in header, got %q", header)
	}
	if !strings.Contains(header, `response="`) {
		t.Fatalf("expected digest response in header, got %q", header)
	}

	params := parseDigestAuthorizationHeaderForTest(t, header)
	cnonce := params["cnonce"]
	if cnonce == "" {
		t.Fatalf("expected cnonce in header, got %q", header)
	}
	response := strings.Trim(params["response"], `"`)
	ha1 := digestHex("user:manage:password", crypto.SHA256)
	ha2 := digestHex("GET:/manage/v2", crypto.SHA256)
	expected := digestHex(ha1+":nonce123:00000001:"+cnonce+":auth:"+ha2, crypto.SHA256)
	if response != expected {
		t.Fatalf("expected response %q, got %q", expected, response)
	}
}

func TestBuildDigestAuthorizationHeaderSupportsSHA256Sess(t *testing.T) {
	t.Parallel()

	header := buildDigestAuthorizationHeader(
		`Digest realm="manage", nonce="nonce123", qop="auth", algorithm=SHA-256-SESS`,
		http.MethodGet,
		"/manage/v2",
		"user",
		"password",
	)
	if header == "" {
		t.Fatal("expected non-empty digest authorization header")
	}
	if !strings.Contains(header, "algorithm=SHA-256-SESS") {
		t.Fatalf("expected SHA-256-SESS algorithm in header, got %q", header)
	}

	params := parseDigestAuthorizationHeaderForTest(t, header)
	cnonce := params["cnonce"]
	if cnonce == "" {
		t.Fatalf("expected cnonce in header, got %q", header)
	}
	response := strings.Trim(params["response"], `"`)
	ha1 := digestHex("user:manage:password", crypto.SHA256)
	ha1 = digestHex(ha1+":nonce123:"+cnonce, crypto.SHA256)
	ha2 := digestHex("GET:/manage/v2", crypto.SHA256)
	expected := digestHex(ha1+":nonce123:00000001:"+cnonce+":auth:"+ha2, crypto.SHA256)
	if response != expected {
		t.Fatalf("expected response %q, got %q", expected, response)
	}
}

func TestBuildDigestAuthorizationHeaderRejectsUnsupportedAlgorithm(t *testing.T) {
	t.Parallel()

	header := buildDigestAuthorizationHeader(
		`Digest realm="manage", nonce="nonce123", qop="auth", algorithm=SHA-512`,
		http.MethodGet,
		"/manage/v2",
		"user",
		"password",
	)
	if header != "" {
		t.Fatalf("expected empty header for unsupported algorithm, got %q", header)
	}
}

func parseDigestAuthorizationHeaderForTest(t *testing.T, header string) map[string]string {
	t.Helper()
	if !strings.HasPrefix(header, "Digest ") {
		t.Fatalf("expected Digest header, got %q", header)
	}
	params := make(map[string]string)
	for _, part := range strings.Split(strings.TrimPrefix(header, "Digest "), ",") {
		part = strings.TrimSpace(part)
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		params[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"`)
	}
	return params
}

func TestFetchClusterVersionParsesNestedVersion(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manage/v2" {
			t.Fatalf("expected /manage/v2 path, got %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"local-cluster-default":{"version":"12.0.0","effective-version":12000000}}`))
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	version, err := client.fetchClusterVersion(context.Background())
	if err != nil {
		t.Fatalf("fetchClusterVersion returned error: %v", err)
	}
	if version != "12.0.0" {
		t.Fatalf("expected version 12.0.0, got %s", version)
	}
}

func TestResolveClusterNameParsesVersionEnvelopeKey(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manage/v2/clusters":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errorResponse":{"message":"not found"}}`))
		case "/manage/v2":
			w.WriteHeader(http.StatusOK)
			// MarkLogic 12 version envelope: envelope key is "local-cluster-{x}",
			// actual cluster name is in the "name" field.
			_, _ = w.Write([]byte(`{"local-cluster-default":{"id":"7743706418977919939","name":"node-0.node.ml-dynamic-host.svc.cluster.local-cluster","version":"12.0.1","effective-version":12000001}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	clusterName, err := client.ResolveClusterName(context.Background())
	if err != nil {
		t.Fatalf("ResolveClusterName returned error: %v", err)
	}
	// The "name" field inside the version envelope is the actual MarkLogic cluster name.
	if clusterName != "node-0.node.ml-dynamic-host.svc.cluster.local-cluster" {
		t.Fatalf("expected cluster name from 'name' field in version envelope, got %s", clusterName)
	}
}

func TestResolveClusterNameParsesExplicitClusterName(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manage/v2/clusters":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"cluster-name":"ml-dynamic-cluster"}`))
		case "/manage/v2":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"cluster-name":"should-not-be-used"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	clusterName, err := client.ResolveClusterName(context.Background())
	if err != nil {
		t.Fatalf("ResolveClusterName returned error: %v", err)
	}
	if clusterName != "ml-dynamic-cluster" {
		t.Fatalf("expected cluster name ml-dynamic-cluster, got %s", clusterName)
	}
}

func TestResolveClusterNamePrefersClusterListEnvelope(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manage/v2/clusters":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"cluster-default-list":{"list-items":{"list-item":[{"nameref":"actual-cluster-name"}]}}}`))
		case "/manage/v2":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"cluster-name":"fallback-cluster"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	clusterName, err := client.ResolveClusterName(context.Background())
	if err != nil {
		t.Fatalf("ResolveClusterName returned error: %v", err)
	}
	if clusterName != "actual-cluster-name" {
		t.Fatalf("expected cluster name actual-cluster-name, got %s", clusterName)
	}
}

func TestResolveClusterNameCandidatesFromClusterListIncludesIdrefAndNameref(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manage/v2/clusters":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"cluster-default-list":{"list-items":{"list-item":[{"nameref":"local-cluster-default","idref":"actual-cluster-id"}]}}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	candidates, err := client.ResolveClusterNameCandidates(context.Background())
	if err != nil {
		t.Fatalf("ResolveClusterNameCandidates returned error: %v", err)
	}

	expected := []string{"actual-cluster-id", "local-cluster-default"}
	if len(candidates) < len(expected) {
		t.Fatalf("expected at least %d cluster name candidates, got %v", len(expected), candidates)
	}
	for i, candidate := range expected {
		if candidates[i] != candidate {
			t.Fatalf("expected candidate order prefix %v, got %v", expected, candidates)
		}
	}
}

// TestResolveClusterNameCandidatesVersionEnvelopePreservesInnerNameOrder verifies that
// when /manage/v2/clusters returns a version-envelope response (MarkLogic 12 format),
// the inner "name" field is listed before the raw envelope key in the candidate slice,
// ensuring callers try the authoritative cluster name first.
func TestResolveClusterNameCandidatesVersionEnvelopePreservesInnerNameOrder(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manage/v2/clusters":
			w.WriteHeader(http.StatusOK)
			// MarkLogic 12 version-envelope response from GET /manage/v2/clusters:
			// the envelope key is "local-cluster-default"; the actual cluster name
			// is in the nested "name" field.
			_, _ = w.Write([]byte(`{"local-cluster-default":{"id":"7743706418977919939","name":"node-0.node.ml-dynamic-host.svc.cluster.local-cluster","version":"12.0.1","effective-version":12000001}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	candidates, err := client.ResolveClusterNameCandidates(context.Background())
	if err != nil {
		t.Fatalf("ResolveClusterNameCandidates returned error: %v", err)
	}

	// The inner "name" must appear before the raw envelope key.
	innerName := "node-0.node.ml-dynamic-host.svc.cluster.local-cluster"
	envelopeKey := "local-cluster-default"

	innerIdx := -1
	envelopeIdx := -1
	for i, c := range candidates {
		if c == innerName {
			innerIdx = i
		}
		if c == envelopeKey {
			envelopeIdx = i
		}
	}

	if innerIdx == -1 {
		t.Fatalf("expected candidate %q to be present, got %v", innerName, candidates)
	}
	if envelopeIdx == -1 {
		t.Fatalf("expected candidate %q to be present, got %v", envelopeKey, candidates)
	}
	if innerIdx >= envelopeIdx {
		t.Fatalf("expected inner name %q (idx %d) to appear before envelope key %q (idx %d) in %v",
			innerName, innerIdx, envelopeKey, envelopeIdx, candidates)
	}
}

func TestListHostsStatusParsesHostStatusListEnvelope(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manage/v2/hosts" {
			t.Fatalf("expected /manage/v2/hosts path, got %s", r.URL.Path)
		}
		if r.URL.Query().Get("view") != "status" {
			t.Fatalf("expected view=status, got %s", r.URL.Query().Get("view"))
		}
		if r.URL.Query().Get("format") != "json" {
			t.Fatalf("expected format=json, got %s", r.URL.Query().Get("format"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"host-status-list":{"summary":{"total-hosts-offline":{"units":"quantity","value":0}},"status-list-items":{"status-list-item":[{"nameref":"node-0.node.default.svc.cluster.local","version":"12.0-1"}]}}}`))
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	hosts, err := client.ListHostsStatus(context.Background())
	if err != nil {
		t.Fatalf("ListHostsStatus returned error: %v", err)
	}
	if len(hosts) != 1 {
		t.Fatalf("expected 1 host, got %d", len(hosts))
	}
	if hosts[0].Name != "node-0.node.default.svc.cluster.local" {
		t.Fatalf("expected host name node-0.node.default.svc.cluster.local, got %s", hosts[0].Name)
	}
	if !hosts[0].Online {
		t.Fatalf("expected host to be online")
	}
	if hosts[0].Version != "12.0-1" {
		t.Fatalf("expected version 12.0-1, got %s", hosts[0].Version)
	}
}

func TestListHostsStatusUsesSummaryWhenItemStatusMissing(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"host-status-list":{"status-list-summary":{"total-hosts-offline":{"units":"quantity","value":1}},"status-list-items":{"status-list-item":[{"nameref":"node-0.node.default.svc.cluster.local"}]}}}`))
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	hosts, err := client.ListHostsStatus(context.Background())
	if err != nil {
		t.Fatalf("ListHostsStatus returned error: %v", err)
	}
	if len(hosts) != 1 {
		t.Fatalf("expected 1 host, got %d", len(hosts))
	}
	if hosts[0].Online {
		t.Fatalf("expected host to be inferred offline when total-hosts-offline > 0")
	}
}

func TestListHostsStatusUsesStatusListSummaryWhenItemStatusMissing(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"host-status-list":{"status-list-summary":{"total-hosts-offline":{"units":"quantity","value":0}},"status-list-items":{"status-list-item":[{"nameref":"node-0.node.default.svc.cluster.local"}]}}}`))
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	hosts, err := client.ListHostsStatus(context.Background())
	if err != nil {
		t.Fatalf("ListHostsStatus returned error: %v", err)
	}
	if len(hosts) != 1 {
		t.Fatalf("expected 1 host, got %d", len(hosts))
	}
	if !hosts[0].Online {
		t.Fatalf("expected host to be inferred online when total-hosts-offline == 0")
	}
}

func TestListHostsStatusParsesHostDefaultListEnvelope(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"host-default-list":{"list-items":{"list-item":[{"nameref":"node-0","status":"online","version":"12.0-1"}]}}}`))
	}))
	defer server.Close()

	client := &managementClient{
		baseURL:    server.URL,
		username:   "user",
		password:   "password",
		httpClient: server.Client(),
	}

	hosts, err := client.ListHostsStatus(context.Background())
	if err != nil {
		t.Fatalf("ListHostsStatus returned error: %v", err)
	}
	if len(hosts) != 1 {
		t.Fatalf("expected 1 host, got %d", len(hosts))
	}
	if hosts[0].Name != "node-0" {
		t.Fatalf("expected host name node-0, got %s", hosts[0].Name)
	}
}
