package gateway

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
)

func TestDCRRejectsOversizedOrRefreshOnlyRegistration(t *testing.T) {
	s := testServer(t, Config{})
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
	s := testServer(t, Config{Tools: []Tool{{Name: "mutate"}}, Call: func(context.Context, string, map[string]any) (any, error) {
		calls.Add(1)
		return "{}", nil
	}})
	creds, _ := s.Credentials()
	fields := url.Values{"client_id": {creds["client_id"]}, "client_secret": {creds["client_secret"]}, "grant_type": {grantClient}}
	token := response[tokenResponse](t, form(s, "/token", fields, nil), 200).Access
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
	s := testServer(t, Config{})
	c := registerTestClient(t, s, testCallback, authPost)
	verifier := randomToken(48)
	consent, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, testCallback))
	code := approve(t, s, consent, cookie)
	params := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {grantCode},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	issued := response[tokenResponse](t, form(s, "/token", params, nil), 200)
	now := time.Now().Unix()
	if err := s.store.update(context.Background(), func(data *state) error {
		data.DCR = attemptWindow{Count: maxRegistrations - 1, Until: now + 30}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	registerTestClient(t, s, testCallback, authPost)
	headers := map[string]string{"Content-Type": "application/json"}
	register := func() *httptest.ResponseRecorder {
		return request(s, http.MethodPost, "/register", registrationBody(testCallback, authPost), headers)
	}
	next := testServer(t, Config{Root: s.cfg.Root})
	w := request(next, http.MethodPost, "/register", registrationBody(testCallback, authPost), headers)
	oauthError(t, w, http.StatusTooManyRequests, "temporarily_unavailable")
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing registration Retry-After")
	}

	if err := s.store.update(context.Background(), func(data *state) error {
		data.DCR = attemptWindow{}
		for i := range maxUnapprovedClients - 1 {
			data.Clients[fmt.Sprint(i)] = client{InactiveAfter: now + 100}
		}
		active := data.Clients[c.ID]
		active.InactiveAfter = now - 1
		data.Clients[c.ID] = active
		for len(data.Refresh) < maxActiveLinks {
			key := fmt.Sprint(len(data.Refresh))
			data.Refresh[key] = grant{ClientID: c.ID, Expires: now + 100}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oauthError(t, register(), http.StatusServiceUnavailable, "temporarily_unavailable")
	refresh := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {grantRefresh}, "refresh_token": {issued.Refresh}}
	current := response[tokenResponse](t, form(next, "/token", refresh, nil), 200)
	if current.Refresh != issued.Refresh || current.Access == issued.Access {
		t.Fatal("existing grant did not refresh under DCR and link saturation")
	}

	if err := s.store.update(context.Background(), func(data *state) error {
		inactive := data.Clients["0"]
		inactive.InactiveAfter = now - 1
		data.Clients["0"] = inactive
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, register(), http.StatusCreated)
	data, err := s.store.load()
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
	s := testServer(t, Config{StaticRedirectURIs: []string{testCallback}})
	c := registerTestClient(t, s, testCallback, authPost)
	if err := s.store.update(t.Context(), func(data *state) error {
		for i := range maxPendingConsents {
			data.Pending[fmt.Sprint(i)] = consentGrant{codeGrant: codeGrant{grant: grant{
				ClientID: "public-" + fmt.Sprint(i), Expires: time.Now().Unix() + consentTTL,
			}}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	public := authorizationParams(c.ID, randomToken(48), testCallback)
	oauthError(t, request(s, http.MethodGet, "/authorize?"+public.Encode(), "", nil), http.StatusServiceUnavailable, "temporarily_unavailable")
	creds, _ := s.Credentials()
	static := authorizationParams(creds["client_id"], randomToken(48), testCallback)
	fields, cookie := startConsent(t, s, static)
	approve(t, s, fields, cookie)
}

func TestPublicOAuthAdmissionPerPeer(t *testing.T) {
	s := testServer(t, Config{TrustCloudflare: true})
	register := func(peer, visitor string) *httptest.ResponseRecorder {
		return request(s, http.MethodPost, "/register", registrationBody(testCallback, authPost), map[string]string{
			"Content-Type": "application/json", "RemoteAddr": peer,
			"X-Forwarded-Proto": "https", "CF-Ray": "230b030023ae2822-SJC", "CF-Connecting-IP": visitor,
		})
	}
	const proxy = "127.0.0.1:45678"
	const visitor = "192.0.2.51"
	ids := make([]string, 0, maxRegistrationsPerPeer+1)
	for range maxRegistrationsPerPeer {
		ids = append(ids, response[registeredClient](t, register(proxy, visitor), 201).ID)
	}
	oauthError(t, register(proxy, visitor), 429, "temporarily_unavailable")
	ids = append(ids, response[registeredClient](t, register(proxy, "192.0.2.52"), 201).ID)
	const direct = "203.0.113.10:34567"
	for i := range maxRegistrationsPerPeer {
		expectStatus(t, register(direct, fmt.Sprintf("192.0.2.%d", 100+i)), 201)
	}
	oauthError(t, register(direct, "192.0.2.199"), 429, "temporarily_unavailable")

	authorize := func(id, visitor string) *httptest.ResponseRecorder {
		query := authorizationParams(id, randomToken(48), testCallback)
		return request(s, http.MethodGet, "/authorize?"+query.Encode(), "", map[string]string{
			"RemoteAddr": proxy, "X-Forwarded-Proto": "https", "CF-Ray": "230b030023ae2822-SJC", "CF-Connecting-IP": visitor,
		})
	}
	for i := range maxPendingPerPeer {
		expectStatus(t, authorize(ids[i%len(ids)], visitor), 302)
	}
	oauthError(t, authorize(ids[len(ids)-1], visitor), 429, "temporarily_unavailable")
	expectStatus(t, authorize(ids[len(ids)-1], "192.0.2.52"), 302)
	creds, _ := s.Credentials()
	static := authorizationParams(creds["client_id"], randomToken(48), "https://oauth-redirect.googleusercontent.com/r/gemini-harness")
	expectStatus(t, request(s, http.MethodGet, "/authorize?"+static.Encode(), "", map[string]string{
		"RemoteAddr": proxy, "X-Forwarded-Proto": "https", "CF-Ray": "230b030023ae2822-SJC", "CF-Connecting-IP": visitor,
	}), 302)
}

func TestOAuthDirectorySyncRetryAndPublication(t *testing.T) {
	s := testServer(t, Config{})
	attempts := 0
	failures := 1
	s.store.syncDirectory = func(dir *os.File) error {
		attempts++
		if failures > 0 {
			failures--
			return errors.New("directory sync fixture failure")
		}
		return dir.Sync()
	}
	c := registerTestClient(t, s, testCallback, authPost)
	if attempts != 2 {
		t.Fatalf("directory sync attempts = %d, want 2", attempts)
	}
	verifier := randomToken(48)
	fields, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, testCallback))
	code := approve(t, s, fields, cookie)
	params := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {grantCode},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	attempts, failures = 0, 3
	issued := response[tokenResponse](t, form(s, "/token", params, nil), 200)
	if attempts != 3 || issued.Access == "" {
		t.Fatal("published code exchange did not return the issued token after sync retries")
	}
	const ping = `{"jsonrpc":"2.0","method":"ping","id":1}`
	expectStatus(t, mcpTestRequest(s, issued.Access, ping, nil), 200)
	oauthError(t, form(s, "/token", params, nil), 400, "invalid_grant")

	revoke := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "token": {issued.Refresh}}
	for range 2 {
		attempts, failures = 0, 3
		res := form(s, "/revoke", revoke, nil)
		oauthError(t, res, 503, "temporarily_unavailable")
		if attempts != 3 || res.Header().Get("Retry-After") == "" {
			t.Fatal("revoke did not retry and report uncertain durability")
		}
		expectStatus(t, mcpTestRequest(s, issued.Access, ping, nil), 401)
	}
	attempts = 0
	expectStatus(t, form(s, "/revoke", revoke, nil), 200)
	if attempts != 1 {
		t.Fatal("idempotent successful retry did not confirm directory durability")
	}
}

func TestOAuthRevokeRetryForInactiveClient(t *testing.T) {
	s := testServer(t, Config{})
	c := registerTestClient(t, s, testCallback, authPost)
	verifier := randomToken(48)
	fields, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, testCallback))
	code := approve(t, s, fields, cookie)
	params := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {grantCode},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	issued := response[tokenResponse](t, form(s, "/token", params, nil), http.StatusOK)
	if issued.Refresh == "" {
		t.Fatal("client has no refresh grant to revoke")
	}
	revoke := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "token": {"unknown-token"}}
	expectStatus(t, form(s, "/revoke", revoke, nil), http.StatusOK)
	if err := s.store.update(t.Context(), func(data *state) error {
		now := time.Now().Unix()
		registered := data.Clients[c.ID]
		registered.InactiveAfter = now - 1
		data.Clients[c.ID] = registered
		key := sha256Hex(issued.Access)
		access := data.Access[key]
		access.Expires = now - 1
		data.Access[key] = access
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	attempts, failSync := 0, true
	s.store.syncDirectory = func(dir *os.File) error {
		attempts++
		if failSync {
			return errors.New("directory sync fixture failure")
		}
		return dir.Sync()
	}
	revoke.Set("token", issued.Refresh)
	started := time.Now().Unix()
	res := form(s, "/revoke", revoke, nil)
	oauthError(t, res, http.StatusServiceUnavailable, "temporarily_unavailable")
	if attempts != 3 || res.Header().Get("Retry-After") != "1" {
		t.Fatal("revocation did not report persistent directory sync failure")
	}
	data, err := s.store.load()
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Access) != 0 || len(data.Refresh) != 0 {
		t.Fatal("final grant removal was not published")
	}
	retry := data.RevocationRetries[c.ID]
	if retry.TokenDigest != sha256Hex(issued.Refresh) {
		t.Fatal("stored retry digest does not match the submitted token")
	}
	until := retry.Until
	if until < started+revocationRetryTTL || until > time.Now().Unix()+revocationRetryTTL {
		t.Fatalf("revocation retry deadline %d is outside the expected window", until)
	}

	attempts = 0
	revoke.Set("client_secret", "wrong-secret")
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
	revoke.Set("client_secret", c.Secret)
	revoke.Set("client_id", "unknown-client")
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
	revoke.Set("client_id", c.ID)
	revoke.Set("token", issued.Access)
	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusUnauthorized, "invalid_client")
	revoke.Set("token", issued.Refresh)
	params.Set("grant_type", grantRefresh)
	params.Set("refresh_token", issued.Refresh)
	oauthError(t, form(s, "/token", params, nil), http.StatusUnauthorized, "invalid_client")
	if attempts != 0 {
		t.Fatalf("rejected requests attempted directory sync %d times", attempts)
	}

	oauthError(t, form(s, "/revoke", revoke, nil), http.StatusServiceUnavailable, "temporarily_unavailable")
	if attempts != 3 {
		t.Fatalf("idempotent retry attempted directory sync %d times, want 3", attempts)
	}
	attempts, failSync = 0, false
	expectStatus(t, form(s, "/revoke", revoke, nil), http.StatusOK)
	if attempts != 1 {
		t.Fatalf("successful retry attempted directory sync %d times, want 1", attempts)
	}
	if err := s.store.update(t.Context(), func(data *state) error {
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
	trusted := testServer(t, Config{TrustCloudflare: true})
	defaultServer := testServer(t, Config{})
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
		server *Server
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
			if got := item.server.requestIP(r); got != item.want {
				t.Fatalf("consent IP = %q, want %q", got, item.want)
			}
		})
	}
	if unexpected, err := New(Config{Root: t.TempDir(), PublicURL: "https://localhost", TrustCloudflare: true}); err == nil {
		unexpected.Close()
		t.Fatal("trusted Cloudflare accepted a loopback issuer")
	}
	c := registerTestClient(t, trusted, testCallback, authPost)
	consent, headers := startConsent(t, trusted, authorizationParams(c.ID, randomToken(48), testCallback))
	consent.Set("passphrase", "incorrect")
	headers["RemoteAddr"] = proxy
	headers["X-Forwarded-Proto"] = "https"
	headers["CF-Ray"] = "230b030023ae2822-SJC"
	headers["CF-Connecting-IP"] = clientIP
	if err := trusted.store.update(context.Background(), func(data *state) error {
		data.Limits[clientIP] = attemptWindow{Count: maxConsentFailures, Until: time.Now().Unix() + 300}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, form(trusted, "/oauth/consent", consent, headers), http.StatusTooManyRequests)
	headers["CF-Connecting-IP"] = "192.0.2.43"
	expectStatus(t, form(trusted, "/oauth/consent", consent, headers), http.StatusUnauthorized)
	if err := trusted.store.update(context.Background(), func(data *state) error {
		data.Limits[globalConsentLimit] = attemptWindow{Count: maxConsentAttempts, Until: time.Now().Unix() + 300}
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
