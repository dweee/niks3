package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mic92/niks3/server"
	"github.com/Mic92/niks3/server/oidc"
	"github.com/Mic92/niks3/server/oidc/oidctest"
	"github.com/golang-jwt/jwt/v5"
	minio "github.com/minio/minio-go/v7"
)

const readMarker = "X-Niks3-Authenticated-Read"

// startReadProxy serves the read proxy through the server's own route
// registration.
func startReadProxy(t *testing.T, service *server.Service) *httptest.Server {
	t.Helper()

	service.EnableReadProxy = true

	mux := http.NewServeMux()
	service.RegisterReadProxyForTest(mux)

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	return ts
}

// expectMarker requests path and checks both the status and the marker.
func expectMarker(t *testing.T, ts *httptest.Server, method, path string, auth func(*http.Request), code int, want string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, nil)
	ok(t, err)

	// A marker sent by the client must never come back.
	req.Header.Set(readMarker, "true")

	if auth != nil {
		auth(req)
	}

	resp, err := http.DefaultClient.Do(req)
	ok(t, err)

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != code {
		t.Errorf("%s %s: status = %d, want %d", method, path, resp.StatusCode, code)
	}

	if got := strings.Join(resp.Header.Values(readMarker), ","); got != want {
		t.Errorf("%s %s: marker = %q, want %q", method, path, got, want)
	}
}

// TestReadProxyMarker checks the header that a fail-closed proxy requires. It
// must be on every authenticated read, and on no other response.
func TestReadProxyMarker(t *testing.T) {
	t.Parallel()

	m := oidctest.StartMockOIDC(t)
	_, validator := oidctest.NewValidator(t, oidc.Config{
		AllowInsecure: true,
		Providers: map[string]*oidc.ProviderConfig{
			"test": {
				Issuer:   m.Issuer(),
				Audience: m.ClientID,
				Rules: []oidc.Rule{
					{BoundSubject: []string{"reader"}, Scopes: []oidc.Scope{oidc.ScopeRead}},
					{BoundSubject: []string{"builder"}, Scopes: []oidc.Scope{oidc.ScopeWrite}},
				},
			},
		},
	})

	service := createTestServiceWithAuth(t, staticTokenForTests)
	t.Cleanup(service.Close)

	service.OIDCValidator = validator
	service.MTLSProxyHeader = "X-Ssl-Client-Verify"
	service.MTLSSubjectHeader = "X-Ssl-Client-Dn"
	// Without bound subjects every verified certificate is an administrator.
	service.MTLSBoundSubjects = []string{"CN=writer"}
	service.MTLSPinReadRules = []server.PinReadRule{{Subject: "CN=*", Pin: "host-{cn}"}}

	hash := strings.Repeat("a", 32)
	narinfo, nar := hash+".narinfo", "nar/"+hash+strings.Repeat("0", 20)+".nar.zst"

	setupGraphObjects(t, service, map[string][]string{narinfo: {nar}, nar: {}}, []string{narinfo, nar})
	pin(t, service, "host-web-01", hash)

	for _, key := range []string{"nix-cache-info", narinfo, nar} {
		putTestObject(t.Context(), t, service, key, []byte("content"), minio.PutObjectOptions{})
	}

	ts := startReadProxy(t, service)

	bearer := func(token string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
	}
	// Nix sends a netrc entry as Basic auth, with the token as the password.
	netrc := func(token string) func(*http.Request) {
		return func(r *http.Request) { r.SetBasicAuth("oidc", token) }
	}
	token := func(claims jwt.MapClaims) string { return oidctest.SignToken(t, m, claims) }

	admitted := map[string]func(*http.Request){
		"static token": bearer(staticTokenForTests),
		"OIDC reader":  netrc(token(jwt.MapClaims{"sub": "reader"})),
		"OIDC writer":  netrc(token(jwt.MapClaims{"sub": "builder"})),
	}
	rejected := map[string]func(*http.Request){
		"no credentials": nil,
		"garbage token":  netrc("not-a-token"),
		"unknown sub":    netrc(token(jwt.MapClaims{"sub": "stranger"})),
		"wrong audience": netrc(token(jwt.MapClaims{"sub": "reader", "aud": "other"})),
		"expired token":  netrc(token(jwt.MapClaims{"sub": "reader", "exp": 1})),
	}

	for _, path := range []string{"/nix-cache-info", "/" + narinfo, "/" + nar} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for name, auth := range admitted {
				t.Run(name+" "+method+" "+path, func(t *testing.T) {
					t.Parallel()
					expectMarker(t, ts, method, path, auth, http.StatusOK, "true")
				})
			}

			for name, auth := range rejected {
				t.Run(name+" "+method+" "+path, func(t *testing.T) {
					t.Parallel()
					expectMarker(t, ts, method, path, auth, http.StatusUnauthorized, "")
				})
			}
		}
	}

	t.Run("cache miss keeps the marker", func(t *testing.T) {
		t.Parallel()
		// Without it the proxy would report a miss as an authorization error.
		expectMarker(t, ts, http.MethodGet, "/"+strings.Repeat("b", 32)+".narinfo",
			admitted["OIDC reader"], http.StatusNotFound, "true")
	})

	t.Run("pin-scoped client has no read scope to attest", func(t *testing.T) {
		t.Parallel()
		expectMarker(t, ts, http.MethodGet, "/"+narinfo, func(r *http.Request) {
			r.Header.Set("X-Ssl-Client-Verify", "SUCCESS")
			r.Header.Set("X-Ssl-Client-Dn", "CN=web-01")
		}, http.StatusOK, "")
	})
}

func TestReadProxyMarker_PublicReads(t *testing.T) {
	t.Parallel()

	service := createTestService(t)
	t.Cleanup(service.Close)
	putTestObject(t.Context(), t, service, "nix-cache-info", []byte("content"), minio.PutObjectOptions{})

	expectMarker(t, startReadProxy(t, service), http.MethodGet, "/nix-cache-info", nil, http.StatusOK, "")
}
