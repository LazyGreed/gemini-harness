package gateway_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func TestDCRRejectsOversizedOrRefreshOnlyRegistration(t *testing.T) {
	s := testServer(t, gateway.Config{})
	headers := map[string]string{"Content-Type": "application/json"}
	w := request(s, http.MethodPost, "/register", `{"redirect_uris":["`+testCallback+`"],"grant_types":["refresh_token"]}`, headers)
	oauthError(t, w, http.StatusBadRequest, "invalid_client_metadata")
	w = request(s, http.MethodPost, "/register", `{"redirect_uris":["`+testCallback+`"],"unused":"`+strings.Repeat("a", 16<<10)+`"}`, headers)
	expectStatus(t, w, http.StatusRequestEntityTooLarge)
	longCallback := testCallback + strings.Repeat("a", 1500)
	w = request(s, http.MethodPost, "/register", `{"redirect_uris":["`+longCallback+`a","`+longCallback+`b","`+longCallback+`c"]}`, headers)
	oauthError(t, w, http.StatusBadRequest, "invalid_client_metadata")
}

func TestMCPRejectsTokenRevokedDuringBodyRead(t *testing.T) {
	var calls atomic.Int32
	s := testServer(t, gateway.Config{Tools: []gateway.Tool{{Name: "mutate"}}, Call: func(context.Context, string, map[string]any) (any, error) {
		calls.Add(1)
		return "{}", nil
	}})
	creds, _ := s.Credentials()
	fields := url.Values{"client_id": {creds["client_id"]}, "client_secret": {creds["client_secret"]}, "grant_type": {gateway.GrantClient}}
	token := response[gateway.TokenResponse](t, form(s, "/token", fields, nil), 200).Access
	const body = `{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"mutate"}}`
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	started, release := make(chan struct{}), make(chan struct{})
	reader := &heldBody{ctx: ctx, started: started, release: release, reader: strings.NewReader(body)}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, testIssuer+"/mcp", reader)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("gateway handler did not stop after cancellation")
		}
	}()
	go func() {
		defer close(done)
		s.ServeHTTP(w, r)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("gateway returned %d before reading the request body", w.Code)
	case <-ctx.Done():
		t.Fatal("gateway did not start reading the request body before the deadline")
	}
	fields.Set("token", token)
	revoke := httptest.NewRequestWithContext(ctx, http.MethodPost, testIssuer+"/revoke", strings.NewReader(fields.Encode()))
	revoke.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revokeResponse := httptest.NewRecorder()
	s.ServeHTTP(revokeResponse, revoke)
	expectStatus(t, revokeResponse, http.StatusOK)
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("gateway did not complete the request before the deadline")
	}
	expectStatus(t, w, 401)
	if n := calls.Load(); n != 0 {
		t.Fatalf("revoked credential invoked tool %d times", n)
	}
}

func TestDCRSaturationPreservesActiveRefresh(t *testing.T) {
	s := testServer(t, gateway.Config{})
	c := registerTestClient(t, s, testCallback, gateway.AuthPost)
	verifier := oauth.RandomToken(48)
	consent, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, testCallback))
	code := approve(t, s, consent, cookie)
	params := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {gateway.GrantCode},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	issued := response[gateway.TokenResponse](t, form(s, "/token", params, nil), 200)
	now := time.Now().Unix()
	if err := s.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		data.DCR = gateway.AttemptWindow{Count: gateway.MaxRegistrations - 1, Until: now + 30}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registerTestClient(t, s, testCallback, gateway.AuthPost)
	headers := map[string]string{"Content-Type": "application/json"}
	register := func() *httptest.ResponseRecorder {
		return request(s, http.MethodPost, "/register", registrationBody(testCallback, gateway.AuthPost), headers)
	}
	next := testServer(t, gateway.Config{Root: s.Root()})
	w := request(next, http.MethodPost, "/register", registrationBody(testCallback, gateway.AuthPost), headers)
	oauthError(t, w, http.StatusTooManyRequests, "temporarily_unavailable")
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing registration Retry-After")
	}

	if err := s.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		data.DCR = gateway.AttemptWindow{}
		for i := range gateway.MaxUnapprovedClients - 1 {
			data.Clients[fmt.Sprint(i)] = gateway.ClientRecord{InactiveAfter: now + 100}
		}
		active := data.Clients[c.ID]
		active.InactiveAfter = now - 1
		data.Clients[c.ID] = active
		for len(data.Refresh) < gateway.MaxActiveLinks {
			key := fmt.Sprint(len(data.Refresh))
			data.Refresh[key] = gateway.GrantRecord{ClientID: c.ID, Expires: now + 100}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oauthError(t, register(), http.StatusServiceUnavailable, "temporarily_unavailable")
	refresh := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {gateway.GrantRefresh}, "refresh_token": {issued.Refresh}}
	current := response[gateway.TokenResponse](t, form(next, "/token", refresh, nil), 200)
	if current.Refresh != issued.Refresh || current.Access == issued.Access {
		t.Fatal("existing grant did not refresh under DCR and link saturation")
	}

	if err := s.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		inactive := data.Clients["0"]
		inactive.InactiveAfter = now - 1
		data.Clients["0"] = inactive
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, register(), http.StatusCreated)
	data, err := s.LoadOAuthState()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := data.Clients["0"]; exists {
		t.Fatal("expired inactive registration still occupies capacity")
	}
	if active := data.Clients[c.ID]; !active.Approved || active.InactiveAfter <= now {
		t.Fatal("refresh did not preserve and renew the live client")
	}
}

func TestStaticConsentSurvivesPublicSaturation(t *testing.T) {
	s := testServer(t, gateway.Config{StaticRedirectURIs: []string{testCallback}})
	c := registerTestClient(t, s, testCallback, gateway.AuthPost)
	if err := s.UpdateOAuthState(t.Context(), func(data *gateway.OAuthState) error {
		for i := range gateway.MaxPendingConsents {
			data.Pending[fmt.Sprint(i)] = gateway.ConsentGrantRecord{CodeGrantRecord: gateway.CodeGrantRecord{GrantRecord: gateway.GrantRecord{
				ClientID: "public-" + fmt.Sprint(i), Expires: time.Now().Unix() + gateway.ConsentTTL,
			}}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	public := authorizationParams(c.ID, oauth.RandomToken(48), testCallback)
	oauthError(t, request(s, http.MethodGet, "/authorize?"+public.Encode(), "", nil), http.StatusServiceUnavailable, "temporarily_unavailable")
	creds, _ := s.Credentials()
	static := authorizationParams(creds["client_id"], oauth.RandomToken(48), testCallback)
	fields, cookie := startConsent(t, s, static)
	approve(t, s, fields, cookie)
}

func TestPublicOAuthAdmissionPerPeer(t *testing.T) {
	s := testServer(t, gateway.Config{TrustCloudflare: true})
	register := func(peer, visitor string) *httptest.ResponseRecorder {
		return request(s, http.MethodPost, "/register", registrationBody(testCallback, gateway.AuthPost), map[string]string{
			"Content-Type": "application/json", "RemoteAddr": peer,
			"X-Forwarded-Proto": "https", "CF-Ray": "230b030023ae2822-SJC", "CF-Connecting-IP": visitor,
		})
	}
	const proxy = "127.0.0.1:45678"
	const visitor = "192.0.2.51"
	ids := make([]string, 0, gateway.MaxRegistrationsPerPeer+1)
	for range gateway.MaxRegistrationsPerPeer {
		ids = append(ids, response[gateway.RegisteredClient](t, register(proxy, visitor), 201).ID)
	}
	oauthError(t, register(proxy, visitor), 429, "temporarily_unavailable")
	ids = append(ids, response[gateway.RegisteredClient](t, register(proxy, "192.0.2.52"), 201).ID)
	const direct = "203.0.113.10:34567"
	for i := range gateway.MaxRegistrationsPerPeer {
		expectStatus(t, register(direct, fmt.Sprintf("192.0.2.%d", 100+i)), 201)
	}
	oauthError(t, register(direct, "192.0.2.199"), 429, "temporarily_unavailable")

	authorize := func(id, visitor string) *httptest.ResponseRecorder {
		query := authorizationParams(id, oauth.RandomToken(48), testCallback)
		return request(s, http.MethodGet, "/authorize?"+query.Encode(), "", map[string]string{
			"RemoteAddr": proxy, "X-Forwarded-Proto": "https", "CF-Ray": "230b030023ae2822-SJC", "CF-Connecting-IP": visitor,
		})
	}
	for i := range gateway.MaxPendingPerPeer {
		expectStatus(t, authorize(ids[i%len(ids)], visitor), 302)
	}
	oauthError(t, authorize(ids[len(ids)-1], visitor), 429, "temporarily_unavailable")
	expectStatus(t, authorize(ids[len(ids)-1], "192.0.2.52"), 302)
	creds, _ := s.Credentials()
	static := authorizationParams(creds["client_id"], oauth.RandomToken(48), "https://oauth-redirect.googleusercontent.com/r/gemini-harness")
	expectStatus(t, request(s, http.MethodGet, "/authorize?"+static.Encode(), "", map[string]string{
		"RemoteAddr": proxy, "X-Forwarded-Proto": "https", "CF-Ray": "230b030023ae2822-SJC", "CF-Connecting-IP": visitor,
	}), 302)
}

func TestOAuthDirectorySyncRetryAndPublication(t *testing.T) {
	var attempts atomic.Int32
	var failures atomic.Int32
	failures.Store(1)
	s := testServer(t, gateway.Config{
		StoreSyncHook: func(dir *os.File) error {
			attempts.Add(1)
			if failures.Add(-1) >= 0 {
				return errors.New("directory sync fixture failure")
			}
			return dir.Sync()
		},
	})
	// Initialization writes credentials.json and grants.json using StoreSyncHook; reset before testing register.
	attempts.Store(0)
	failures.Store(1)
	c := registerTestClient(t, s, testCallback, gateway.AuthPost)
	if attempts.Load() != 2 {
		t.Fatalf("directory sync attempts = %d, want 2", attempts.Load())
	}
	verifier := oauth.RandomToken(48)
	fields, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, testCallback))
	code := approve(t, s, fields, cookie)
	params := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {gateway.GrantCode},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	attempts.Store(0)
	failures.Store(3)
	issued := response[gateway.TokenResponse](t, form(s, "/token", params, nil), 200)
	if attempts.Load() != 3 || issued.Access == "" {
		t.Fatal("published code exchange did not return the issued token after sync retries")
	}
	const ping = `{"jsonrpc":"2.0","method":"ping","id":1}`
	expectStatus(t, mcpTestRequest(s, issued.Access, ping, nil), 200)
	oauthError(t, form(s, "/token", params, nil), 400, "invalid_grant")

	revoke := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "token": {issued.Refresh}}
	for range 2 {
		attempts.Store(0)
		failures.Store(3)
		res := form(s, "/revoke", revoke, nil)
		oauthError(t, res, 503, "temporarily_unavailable")
		if attempts.Load() != 3 || res.Header().Get("Retry-After") == "" {
			t.Fatal("revoke did not retry and report uncertain durability")
		}
		expectStatus(t, mcpTestRequest(s, issued.Access, ping, nil), 401)
	}
	attempts.Store(0)
	failures.Store(0)
	expectStatus(t, form(s, "/revoke", revoke, nil), 200)
	if attempts.Load() != 1 {
		t.Fatal("idempotent successful retry did not confirm directory durability")
	}
}

func TestOAuthRevokeRetryForInactiveClient(t *testing.T) {
	var attempts atomic.Int32
	var failSync atomic.Bool
	s := testServer(t, gateway.Config{
		StoreSyncHook: func(dir *os.File) error {
			attempts.Add(1)
			if failSync.Load() {
				return errors.New("directory sync fixture failure")
			}
			return dir.Sync()
		},
	})
	c := registerTestClient(t, s, testCallback, gateway.AuthPost)
	verifier := oauth.RandomToken(48)
	fields, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, testCallback))
	code := approve(t, s, fields, cookie)
	params := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {gateway.GrantCode},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	issued := response[gateway.TokenResponse](t, form(s, "/token", params, nil), http.StatusOK)
	if issued.Refresh == "" {
		t.Fatal("client has no refresh grant to revoke")
	}
	revoke := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "token": {"unknown-token"}}
	expectStatus(t, form(s, "/revoke", revoke, nil), http.StatusOK)
	if err := s.UpdateOAuthState(t.Context(), func(data *gateway.OAuthState) error {
		now := time.Now().Unix()
		registered := data.Clients[c.ID]
		registered.InactiveAfter = now - 1
		data.Clients[c.ID] = registered
		key := oauth.SHA256Hex(issued.Access)
		access := data.Access[key]
		access.Expires = now - 1
		data.Access[key] = access
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	attempts.Store(0)
	failSync.Store(true)
	revoke.Set("token", issued.Refresh)
	started := time.Now().Unix()
	res := form(s, "/revoke", revoke, nil)
	oauthError(t, res, http.StatusServiceUnavailable, "temporarily_unavailable")
	if attempts.Load() != 3 || res.Header().Get("Retry-After") != "1" {
		t.Fatal("revocation did not report persistent directory sync failure")
	}
	data, err := s.LoadOAuthState()
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Access) != 0 || len(data.Refresh) != 0 {
		t.Fatal("final grant removal was not published")
	}
	retry := data.RevocationRetries[c.ID]
	if retry.TokenDigest != oauth.SHA256Hex(issued.Refresh) {
		t.Fatal("stored retry digest does not match the submitted token")
	}
	until := retry.Until
	if until < started+gateway.RevocationRetryTTL || until > time.Now().Unix()+gateway.RevocationRetryTTL {
		t.Fatalf("revocation retry deadline %d is outside the expected window", until)
	}

	attempts.Store(0)
	revoke.Set("client_secret", "wrong-secret")
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
	revoke.Set("client_secret", c.Secret)
	revoke.Set("client_id", "unknown-client")
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
	revoke.Set("client_id", c.ID)
	revoke.Set("token", issued.Access)
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
	revoke.Set("token", issued.Refresh)
	params.Set("grant_type", gateway.GrantRefresh)
	params.Set("refresh_token", issued.Refresh)
	oauthError(t, form(s, "/token", params, nil), http.StatusUnauthorized, "invalid_client")
	if attempts.Load() != 0 {
		t.Fatalf("rejected requests attempted directory sync %d times", attempts.Load())
	}

	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusServiceUnavailable, "temporarily_unavailable")
	if attempts.Load() != 3 {
		t.Fatalf("idempotent retry attempted directory sync %d times, want 3", attempts.Load())
	}
	attempts.Store(0)
	failSync.Store(false)
	expectStatus(t, form(s, "/revoke", revoke, nil), http.StatusOK)
	if attempts.Load() != 1 {
		t.Fatalf("successful retry attempted directory sync %d times, want 1", attempts.Load())
	}
	if err := s.UpdateOAuthState(t.Context(), func(data *gateway.OAuthState) error {
		retry := data.RevocationRetries[c.ID]
		if retry.Until != until {
			return errors.New("idempotent retry moved the deadline")
		}
		retry.Until = time.Now().Unix() - 1
		data.RevocationRetries[c.ID] = retry
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
}

func TestConsentCloudflareTrustAndGlobalLimit(t *testing.T) {
	trusted := testServer(t, gateway.Config{TrustCloudflare: true})
	defaultServer := testServer(t, gateway.Config{})
	const clientIP = "192.0.2.42"
	const proxy = "127.0.0.1:443"
	makeRequest := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, testIssuer+"/oauth/consent", nil)
		r.RemoteAddr = proxy
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("CF-Ray", "230b030023ae2822-SJC")
		r.Header.Set("CF-Connecting-IP", clientIP)
		return r
	}
	for _, item := range []struct {
		name   string
		server *gateway.Server
		change func(*http.Request)
		want   string
	}{
		{"trusted", trusted, nil, clientIP},
		{"default", defaultServer, nil, "127.0.0.1"},
		{"direct", trusted, func(r *http.Request) { r.RemoteAddr = "203.0.113.7:443" }, "203.0.113.7"},
		{"alias host", trusted, func(r *http.Request) { r.Host = "localhost" }, "127.0.0.1"},
		{"missing ray", trusted, func(r *http.Request) { r.Header.Del("CF-Ray") }, "127.0.0.1"},
		{"duplicate visitor", trusted, func(r *http.Request) { r.Header.Add("CF-Connecting-IP", "203.0.113.7") }, "127.0.0.1"},
		{"private visitor", trusted, func(r *http.Request) { r.Header.Set("CF-Connecting-IP", "10.0.0.7") }, "127.0.0.1"},
	} {
		t.Run(item.name, func(t *testing.T) {
			r := makeRequest()
			if item.change != nil {
				item.change(r)
			}
			if got := item.server.RequestIP(r); got != item.want {
				t.Fatalf("consent IP = %q, want %q", got, item.want)
			}
		})
	}
	if unexpected, err := gateway.New(gateway.Config{Root: t.TempDir(), PublicURL: "https://localhost", TrustCloudflare: true}); err == nil {
		unexpected.Close()
		t.Fatal("trusted Cloudflare accepted a loopback issuer")
	}
	c := registerTestClient(t, trusted, testCallback, gateway.AuthPost)
	consent, headers := startConsent(t, trusted, authorizationParams(c.ID, oauth.RandomToken(48), testCallback))
	consent.Set("passphrase", "incorrect")
	headers["RemoteAddr"] = proxy
	headers["X-Forwarded-Proto"] = "https"
	headers["CF-Ray"] = "230b030023ae2822-SJC"
	headers["CF-Connecting-IP"] = clientIP
	if err := trusted.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		data.Limits[clientIP] = gateway.AttemptWindow{Count: gateway.MaxConsentFailures, Until: time.Now().Unix() + 300}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, form(trusted, "/oauth/consent", consent, headers), http.StatusTooManyRequests)
	headers["CF-Connecting-IP"] = "192.0.2.43"
	expectStatus(t, form(trusted, "/oauth/consent", consent, headers), http.StatusUnauthorized)
	if err := trusted.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		data.Limits[gateway.GlobalConsentLimit] = gateway.AttemptWindow{Count: gateway.MaxConsentAttempts, Until: time.Now().Unix() + 300}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	headers["CF-Connecting-IP"] = "192.0.2.44"
	expectStatus(t, form(trusted, "/oauth/consent", consent, headers), http.StatusTooManyRequests)
}

type heldBody struct {
	ctx     context.Context
	started chan<- struct{}
	release <-chan struct{}
	once    sync.Once
	reader  io.Reader
}

func (b *heldBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-b.release:
		return b.reader.Read(p)
	}
}
