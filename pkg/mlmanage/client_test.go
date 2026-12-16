// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package mlmanage

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type closeErrorReadCloser struct {
	io.Reader
	err error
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

	err := client.JoinDynamicHost(context.Background(), "node-1.example.test", "", "token")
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

func TestJoinDynamicHostUsesPinnedPodAddressWithoutFollowingRedirect(t *testing.T) {
	const fqdn = "dynamic-0.dynamic.namespace.svc.cluster.local"
	const ip = "2001:db8::10"
	requests := 0
	client := &managementClient{
		baseURL: "https://management.example.test",
		httpClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.URL.String() != "https://[2001:db8::10]:8001/admin/v1/init" || req.Host != fqdn+":8001" {
				t.Fatalf("unexpected init target: url=%s host=%s", req.URL, req.Host)
			}
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Body:       http.NoBody,
				Header:     http.Header{"Location": {"https://" + fqdn + ":8001/admin/v1/init"}},
			}, nil
		})},
	}
	if err := client.JoinDynamicHost(context.Background(), fqdn, ip, "token"); err == nil || !strings.Contains(err.Error(), "returned status 307") || requests != 1 {
		t.Fatalf("pinned request must not follow a redirect: requests=%d err=%v", requests, err)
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

func TestDoJSONAuthenticationChallenges(t *testing.T) {
	t.Parallel()

	digestChallenge := `Digest realm="manage", nonce="nonce123", qop="auth", algorithm=MD5`
	for _, tt := range []struct {
		name       string
		challenges []string
		scheme     string
		reject     bool
		wantCalls  int
	}{
		{name: "basic", challenges: []string{`Basic realm="public"`}, scheme: "Basic", wantCalls: 2},
		{name: "case insensitive basic", challenges: []string{`bAsIc realm="public"`}, scheme: "Basic", wantCalls: 2},
		{name: "prefer digest", challenges: []string{`Basic realm="public"`, digestChallenge}, scheme: "Digest", wantCalls: 2},
		{name: "combined basic then digest", challenges: []string{`Basic realm="public", ` + digestChallenge}, scheme: "Digest", wantCalls: 2},
		{name: "combined digest then basic", challenges: []string{digestChallenge + `, Basic realm="public"`}, scheme: "Digest", wantCalls: 2},
		{name: "unsupported before basic", challenges: []string{`Bearer realm="public", Basic realm="public"`}, scheme: "Basic", wantCalls: 2},
		{name: "unsupported token68 before basic", challenges: []string{`Negotiate YWJj==, Basic realm="public"`}, scheme: "Basic", wantCalls: 2},
		{name: "comma in unsupported quoted value", challenges: []string{`Bearer realm="public, Basic realm=fake", Basic realm="real"`}, scheme: "Basic", wantCalls: 2},
		{name: "no scheme within quoted value", challenges: []string{`Bearer realm="public, Basic realm=fake"`}, reject: true, wantCalls: 1},
		{name: "quoted escape before basic", challenges: []string{`Bearer realm="public\" , Basic realm=fake", Basic realm="real"`}, scheme: "Basic", wantCalls: 2},
		{name: "case and tab before digest", challenges: []string{"Basic realm=\"public\", dIgEsT\trealm=\"manage\", nonce=\"nonce123\", qop=\"auth\""}, scheme: "Digest", wantCalls: 2},
		{name: "digest unsupported qop then basic", challenges: []string{`Digest realm="manage", nonce="nonce123", qop="auth-int", Basic realm="public"`}, scheme: "Basic", wantCalls: 2},
		{name: "digest empty qop then basic", challenges: []string{`Digest realm="manage", nonce="nonce123", qop="", Basic realm="public"`}, scheme: "Basic", wantCalls: 2},
		{name: "digest quoted qop list and realm", challenges: []string{`Basic realm="public", Digest realm="manage,service", nonce="nonce123", qop="auth-int,auth"`}, scheme: "Digest", wantCalls: 2},
		{name: "unsupported quoted digest is not a challenge", challenges: []string{`Bearer realm="public, Digest realm=fake"`}, reject: true, wantCalls: 1},
		{name: "unterminated quoted value", challenges: []string{`Bearer realm="public, Basic realm=ignored`}, reject: true, wantCalls: 1},
		{name: "digest unsupported algorithm then digest", challenges: []string{`Digest realm="manage", nonce="nonce123", algorithm=SHA-512, ` + digestChallenge}, scheme: "Digest", wantCalls: 2},
		{name: "multiple fields with combined challenges", challenges: []string{`Bearer realm="x", Basic realm="public"`, `Negotiate, ` + digestChallenge}, scheme: "Digest", wantCalls: 2},
		{name: "rejected basic credentials", challenges: []string{`Basic realm="public"`}, scheme: "Basic", reject: true, wantCalls: 2},
		{name: "unsupported challenge", challenges: []string{`Bearer realm="public"`}, reject: true, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodPost || r.URL.Path != "/manage/v2/groups" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				var payload map[string]string
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode request body: %v", err)
				}
				if payload["group-name"] != "DynamicEval" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("authentication retry must preserve the request body and content type")
				}
				if calls == 1 {
					if r.Header.Get("Authorization") != "" {
						t.Error("initial request must not send credentials before a challenge")
					}
				} else if tt.scheme == "Basic" {
					user, password, ok := r.BasicAuth()
					if !ok || user != "user" || password != "password" {
						t.Error("retry must use the configured Basic credentials")
					}
				} else if !strings.HasPrefix(r.Header.Get("Authorization"), tt.scheme+" ") {
					t.Errorf("retry must use %s authentication", tt.scheme)
				}

				if calls == 1 || tt.reject {
					for _, challenge := range tt.challenges {
						w.Header().Add("WWW-Authenticate", challenge)
					}
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusCreated)
			}))
			defer server.Close()

			client := &managementClient{allowBasicAuth: true, baseURL: server.URL, username: "user", password: "password", httpClient: server.Client()}
			_, _, err := client.doJSON(context.Background(), http.MethodPost, "/manage/v2/groups", nil, map[string]string{"group-name": "DynamicEval"}, http.StatusCreated)
			if tt.reject {
				if err == nil || !strings.Contains(err.Error(), "status 401") {
					t.Errorf("expected explicit unauthorized error, got %v", err)
				}
			} else if err != nil {
				t.Errorf("authenticated request failed: %v", err)
			}
			if calls != tt.wantCalls {
				t.Errorf("expected %d requests, got %d", tt.wantCalls, calls)
			}
		})
	}
}

func TestDigestChallengeQuotedValues(t *testing.T) {
	t.Parallel()

	challenge := `Digest realm="manage,service", nonce="n,123", qop="auth-int,auth", algorithm=SHA-256`
	header := buildDigestAuthorizationHeader(challenge, http.MethodGet, "/manage/v2", "user", "password")
	if !strings.HasPrefix(header, "Digest ") || !strings.Contains(header, `realm="manage,service"`) ||
		!strings.Contains(header, `nonce="n,123"`) || !strings.Contains(header, "qop=auth") {
		t.Fatalf("quoted comma values were not preserved: %q", header)
	}
	parts := parseDigestChallenge(header)
	if parts["realm"] != "manage,service" || parts["nonce"] != "n,123" {
		t.Fatalf("authorization values were not preserved: %#v", parts)
	}
	ha1 := digestHex("user:manage,service:password", crypto.SHA256)
	ha2 := digestHex("GET:/manage/v2", crypto.SHA256)
	expected := digestHex(ha1+":n,123:00000001:"+parts["cnonce"]+":auth:"+ha2, crypto.SHA256)
	if parts["response"] != expected {
		t.Fatalf("digest was computed with incorrect quoted values")
	}
}

func TestDigestChallengeEscapedQuotedValues(t *testing.T) {
	t.Parallel()

	challenge := `Digest realm="quoted\"realm", nonce="n\\123", opaque="a\"b", qop="auth"`
	header := buildDigestAuthorizationHeader(challenge, http.MethodGet, "/manage/v2", "user", "password")
	values := parseDigestChallenge(header)
	if values["realm"] != `quoted"realm` || values["nonce"] != `n\123` || values["opaque"] != `a"b` {
		t.Fatalf("escaped values were not preserved: %#v", values)
	}
	ha1 := digestHex(`user:quoted"realm:password`, crypto.MD5)
	ha2 := digestHex("GET:/manage/v2", crypto.MD5)
	expected := digestHex(ha1+`:`+`n\123`+`:00000001:`+values["cnonce"]+`:auth:`+ha2, crypto.MD5)
	if values["response"] != expected {
		t.Fatal("digest was computed with incorrect escaped values")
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

func TestListGroupHostsPreservesHostIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		rawID  string
		hostID string
	}{
		{name: "string ID", rawID: `"11167043736970146857"`, hostID: "11167043736970146857"},
		{name: "numeric ID beyond float precision", rawID: `11167043736970146857`, hostID: "11167043736970146857"},
		{name: "maximum unsigned numeric ID", rawID: `18446744073709551615`, hostID: "18446744073709551615"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/manage/v2/hosts" ||
					r.URL.Query().Get("group-id") != "dynamic" ||
					r.URL.Query().Get("view") != "status" || r.URL.Query().Get("format") != "json" {
					t.Errorf("unexpected group-list request: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"host-status-list":{"status-list-items":{"status-list-item":[{"nameref":"dynamic-1.example.test","idref":%s,"status":"online"}]}}}`, test.rawID)
			}))
			defer server.Close()

			client := &managementClient{baseURL: server.URL, httpClient: server.Client()}
			hosts, err := client.ListGroupHosts(context.Background(), "dynamic")
			if err != nil {
				t.Fatalf("ListGroupHosts returned error: %v", err)
			}
			if len(hosts) != 1 {
				t.Fatalf("expected one group host, got %d", len(hosts))
			}
			want := GroupHost{Name: "dynamic-1.example.test", HostID: test.hostID, Online: true}
			if hosts[0] != want {
				t.Fatalf("group host = %+v, want %+v", hosts[0], want)
			}
		})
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

type failingReadCloser struct {
	err      error
	closeErr error
}

func (body failingReadCloser) Read([]byte) (int, error) { return 0, body.err }
func (body failingReadCloser) Close() error             { return body.closeErr }

// Once the request was sent, every failure leaves the outcome unknown, so each error must identify
// the init operation (callers recognize it from the message) while keeping its cause.
func TestJoinDynamicHostErrorsAfterSendIdentifyTheInitOperation(t *testing.T) {
	t.Parallel()

	readErr := io.ErrUnexpectedEOF
	closeErr := errors.New("close response body")
	for _, tc := range []struct {
		name    string
		respond func() (*http.Response, error)
		cause   error
	}{
		{name: "response body cut off after an accepted init", cause: readErr, respond: func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusAccepted, Body: failingReadCloser{err: readErr}, Header: make(http.Header)}, nil
		}},
		{name: "response body fails to close after success", cause: closeErr, respond: func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: closeErrorReadCloser{Reader: strings.NewReader(""), err: closeErr}, Header: make(http.Header)}, nil
		}},
		{name: "request fails without a response", cause: context.DeadlineExceeded, respond: func() (*http.Response, error) {
			return nil, context.DeadlineExceeded
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &managementClient{
				baseURL:    "http://management.example.test",
				httpClient: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return tc.respond() })},
			}
			err := client.JoinDynamicHost(context.Background(), "node-1.example.test", "", "token")
			if err == nil || IsDynamicInitNotSent(err) || !strings.Contains(err.Error(), "/admin/v1/init") {
				t.Fatalf("the error must identify the init operation, got %v", err)
			}
			if !errors.Is(err, tc.cause) {
				t.Fatalf("the cause must be preserved, got %v", err)
			}
		})
	}

	// An invalid Pod IP is rejected before anything is sent, so it is not an init outcome.
	client := &managementClient{baseURL: "http://management.example.test", httpClient: http.DefaultClient}
	if err := client.JoinDynamicHost(context.Background(), "node-1.example.test", "not-an-ip", "token"); err == nil || strings.Contains(err.Error(), "/admin/v1/init") {
		t.Fatalf("a request that was never sent must not look like an init outcome: %v", err)
	}
}

func TestJoinDynamicHostPartialWriteRemainsUncertain(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	defer clientSide.Close()
	defer serverSide.Close()
	read := make(chan error, 1)
	go func() {
		// Terminate mid-header, before WroteRequest can report success.
		prefix := make([]byte, len("POST "))
		_, err := io.ReadFull(serverSide, prefix)
		if string(prefix) != "POST " {
			t.Errorf("missing POST prefix: %q", prefix)
		}
		serverSide.Close()
		read <- err
	}()
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return clientSide, nil
	}}
	c := NewClient(ClientOptions{HTTPClient: &http.Client{Transport: tr, Timeout: 5 * time.Second}})
	err := c.JoinDynamicHost(t.Context(), "node", "192.0.2.1", "secret")
	clientSide.Close()
	if readErr := <-read; readErr != nil || err == nil || IsDynamicInitNotSent(err) {
		t.Fatalf("partial write must require a membership check: read=%v err=%v", readErr, err)
	}
}

func TestJoinDynamicHostReusedConnectionAndFailedRetry(t *testing.T) {
	// Even a final handshake failure does not disprove an earlier write.
	certErr := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	c := NewClient(ClientOptions{UseTLS: true, HTTPClient: &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(r.Context())
		trace.GetConn(r.URL.Host)
		trace.GotConn(httptrace.GotConnInfo{Reused: true})
		trace.GetConn(r.URL.Host)
		return nil, certErr
	})}})
	err := c.JoinDynamicHost(t.Context(), "node", "192.0.2.1", "secret")
	if !errors.Is(err, certErr) || IsDynamicInitNotSent(err) {
		t.Fatalf("retry lost evidence of the first connection: %v", err)
	}
}

func TestManagementAuthenticationRequiresExplicitBasic(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected authentication retry")
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="public"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	opts := ClientOptions{Host: strings.TrimPrefix(server.URL, "http://"), Username: "user", Password: "test"}
	for _, c := range []*managementClient{NewClient(opts).(*managementClient), NewCredentialClient(opts).(*managementClient), newWorkloadClient(opts).manage} {
		resp, err := c.doRequestWithAuth(context.Background(), http.MethodGet, c.baseURL, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("got %d", resp.StatusCode)
		}
	}
	if calls != 3 {
		t.Fatalf("expected one request per client, got %d", calls)
	}
}

func TestPinnedJoinVerifiesDNSNameAndConfiguredCA(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com:8001" || r.TLS.ServerName != "example.com" {
			t.Error("wrong join identity")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	for _, tc := range []struct {
		name  string
		roots *x509.CertPool
		ok    bool
	}{
		{"example.com", roots, true}, {"wrong.invalid", roots, false}, {"example.com", x509.NewCertPool(), false},
		{"example.com", nil, true}, // Self-signed compatibility still sends the Pod DNS name as SNI.
	} {
		c := newManagementClient(ClientOptions{Host: "bootstrap", UseTLS: true, RootCAs: tc.roots, InsecureSkipVerify: true})
		tr := c.httpClient.Transport.(*http.Transport)
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "192.0.2.1:8001" {
				return nil, fmt.Errorf("unexpected destination %s", address)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		err := c.JoinDynamicHost(context.Background(), tc.name, "192.0.2.1", "test")
		var tlsErr *tls.CertificateVerificationError
		if tc.ok && err != nil || !tc.ok && !errors.As(err, &tlsErr) {
			t.Fatalf("host=%s success=%t error=%v", tc.name, tc.ok, err)
		}
		if !tc.ok && (!strings.Contains(err.Error(), "DNS SAN") || !strings.Contains(err.Error(), tc.name)) {
			t.Fatalf("missing remediation or DNS name: %v", err)
		}
		if tr.TLSClientConfig.ServerName != "" {
			t.Fatal("join changed shared TLS settings")
		}
	}
}

func TestManagementSelfSignedBasicDoesNotFollowRedirects(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manage/v2/groups" {
			t.Error("management request followed a redirect")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		user, password, ok := r.BasicAuth()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="manage"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if user != "user" || password != "test" {
			t.Error("unexpected credentials")
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	c := newManagementClient(ClientOptions{
		Host: strings.TrimPrefix(server.URL, "https://"), Username: "user", Password: "test",
		UseTLS: true, InsecureSkipVerify: true, AllowBasicAuth: true,
	})
	resp, err := c.doRequestWithAuth(t.Context(), http.MethodPost, c.baseURL+"/manage/v2/groups", nil, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("got %d, expected the original redirect response", resp.StatusCode)
	}
}

func TestManagementServerVerifiesCAAndSubjectAlternativeName(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com:8002" || r.TLS.ServerName != "example.com" {
			t.Error("unexpected management server name")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	for _, tc := range []struct {
		name  string
		roots *x509.CertPool
		ok    bool
	}{
		{"example.com", roots, true}, {"wrong.invalid", roots, false}, {"example.com", x509.NewCertPool(), false},
	} {
		c := newManagementClient(ClientOptions{Host: tc.name, UseTLS: true, RootCAs: tc.roots})
		tr := c.httpClient.Transport.(*http.Transport)
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != tc.name+":8002" {
				return nil, fmt.Errorf("unexpected destination %s", address)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		resp, err := c.doRequestWithAuth(t.Context(), http.MethodGet, c.baseURL+"/manage/v2/hosts", nil, nil)
		if resp != nil {
			resp.Body.Close()
		}
		if tc.ok {
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("trusted management endpoint rejected: %v", err)
			}
		} else if !IsCertificateVerificationError(err) || !strings.Contains(err.Error(), "DNS SAN") || !strings.Contains(err.Error(), tc.name) {
			t.Fatalf("expected a certificate error identifying the host and remedy: %v", err)
		}
	}
}
