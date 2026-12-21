package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(base string) Config {
	return Config{PublicURL: base, APIURL: base, AuthURL: base, Key: make([]byte, 32), AllowedOrigins: []string{base}}
}
func TestRequestedBusinessScopes(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      []string
		invalid   bool
	}{
		{"chatgpt identity additions", "openid email mcp.read catalog.entity.edit", []string{"mcp.read", "catalog.entity.edit"}, false},
		{"profile and duplicates", "profile mcp.read mcp.read", []string{"mcp.read"}, false},
		{"cached connector superset narrowed to supported", "openid email mcp.read catalog.entity.edit catalog.definitions.manage catalog.import.submit *", []string{"mcp.read", "catalog.entity.edit"}, false},
		{"unknown permission only", "openid catalog.superuser", nil, true},
		{"identity only never expands", "openid email profile", nil, true},
		{"scope is case sensitive", "MCP.READ", nil, true},
		{"omitted scopes offer minimal consent", "", []string{"mcp.read", "catalog.entity.edit"}, false},
		{"wildcard only cannot be delegated", "*", nil, true},
		{"management only cannot be delegated", "catalog.definitions.manage", nil, true},
		{"lifecycle management cannot be delegated", "catalog.lifecycle.manage", nil, true},
		{"editor grants stay unchanged", "catalog.entity.edit catalog.relation.edit", []string{"catalog.entity.edit", "catalog.relation.edit"}, false},
		{"import submit only is rejected", "openid catalog.import.submit", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := requestedBusinessScopes(tc.raw)
			if (err != nil) != tc.invalid || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, %v; want %v, invalid=%v", got, err, tc.want, tc.invalid)
			}
		})
	}
}
func principalContext(p Principal) context.Context {
	if p.PAT != "" && p.Grant.Scopes == nil {
		p.Grant.Scopes = []string{"catalog.entity.edit"}
	}
	var ctx context.Context
	auth.RequireBearerToken(func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{UserID: p.Grant.UserID, Expiration: time.Now().Add(time.Hour), Extra: map[string]any{"principal": p}}, nil
	}, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ctx = r.Context() })).ServeHTTP(httptest.NewRecorder(), withBearer(httptest.NewRequest("POST", "http://localhost/mcp", nil), "mfm_test"))
	return ctx
}
func withBearer(r *http.Request, token string) *http.Request {
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}
func TestSecretEncryption(t *testing.T) {
	key := make([]byte, 32)
	b, e := encrypt(key, "grant-a", "secret")
	if e != nil {
		t.Fatal(e)
	}
	if got, e := decrypt(key, "grant-a", b); e != nil || got != "secret" {
		t.Fatal("round trip failed")
	}
	if _, e := decrypt(key, "grant-b", b); e == nil {
		t.Fatal("AAD binding failed")
	}
	b[len(b)-1] ^= 1
	if _, e := decrypt(key, "grant-a", b); e == nil {
		t.Fatal("tampering accepted")
	}
}
func TestAPIPathIsolation(t *testing.T) {
	for _, p := range []string{"https://evil.test/api/catalog/entities", "//evil.test/api/x", "/api/../auth/me", "/api/%2e%2e/auth/me", "/api/%252e%252e/auth/me", "/api/catalog%2finternal/x", "/api/internal/x", "/api/catalog/internal/x", "/api/auth/tokens", "/api/oauth/authorize", "/api/setup", "/api/catalog/entities?token=x", "/api/catalog/entities#x", "/api/catalog\\..\\auth"} {
		if _, e := safeAPIPath(p); e == nil {
			t.Errorf("unsafe path accepted: %s", p)
		}
	}
	for _, p := range []string{"/api/catalog/entities", "/api/admin/catalog-definitions", "/api/storage/assets", "/api/community/posts/123", "/api/catalog/entities/abc/links"} {
		if _, e := safeAPIPath(p); e != nil {
			t.Errorf("public API rejected: %s: %v", p, e)
		}
	}
}
func TestReadOnlyAndCredentialIsolation(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer mfp_private" || r.Header.Get("Cookie") != "" {
			t.Error("wrong credential forwarded")
		}
		writeJSON(w, 409, map[string]any{"error": "version_conflict", "current_version": 2})
	}))
	defer up.Close()
	s := New(testConfig(up.URL), nil)
	readonly := principalContext(Principal{Grant: Grant{UserID: "u", Scopes: []string{"mcp.read"}}})
	if !failedResult(s.callAPI(readonly, APIInput{Method: "POST", Path: "/api/catalog/workspaces", Body: map[string]any{"name": "x"}})) || hits.Load() != 0 {
		t.Fatal("read-only grant performed mutation")
	}
	ctx := principalContext(Principal{Grant: Grant{UserID: "u", Scopes: []string{"catalog.entity.edit"}}, PAT: "mfp_private"})
	res := s.callAPI(ctx, APIInput{Method: "PUT", Path: "/api/catalog/workspaces/" + gWork + "/changes", Body: map[string]any{"expected_version": 1}})
	data := res.StructuredContent.(map[string]any)
	if data["status"] != 409 || res.IsError || data["ok"] != false || data["error"] != "version_conflict" || hits.Load() != 1 {
		t.Fatal("conflict changed/replayed")
	}
	if strings.Contains(mustJSON(data), "mfp_private") {
		t.Fatal("credential leaked")
	}
	s.callAPI(ctx, APIInput{Method: "GET", Path: "/api/catalog/entities", Headers: map[string]string{"Authorization": "Bearer attacker"}})
	if hits.Load() != 1 {
		t.Fatal("header override accepted")
	}
}

type failingTransport struct{ calls atomic.Int32 }

func (f *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls.Add(1)
	return nil, fmt.Errorf("uncertain upstream result")
}
func TestUnknownWriteNeverReplayed(t *testing.T) {
	s := New(testConfig("http://localhost"), nil)
	f := &failingTransport{}
	s.HTTP.Transport = f
	ctx := principalContext(Principal{PAT: "mfp_test"})
	r := s.callAPI(ctx, APIInput{Method: "POST", Path: "/api/catalog/workspaces/" + gWork + "/commits", Body: map[string]any{"id": gOther, "expected_version": 2, "message": "Save edits"}})
	if f.calls.Load() != 1 || r.StructuredContent.(map[string]any)["outcome"] != "unknown" {
		t.Fatal("unknown write replayed or classified as unapplied")
	}
}
func TestKnownBusyReceiptPreserved(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, 503, map[string]any{"error": "transaction_busy", "applied": false})
	}))
	defer up.Close()
	s := New(testConfig(up.URL), nil)
	r := s.callAPI(principalContext(Principal{PAT: "pat"}), APIInput{Method: "POST", Path: "/api/catalog/workspaces/" + gWork + "/commits"})
	v := r.StructuredContent.(map[string]any)
	d := v["data"].(map[string]any)
	if d["error"] != "transaction_busy" || d["applied"] != false || v["headers"].(map[string]string)["Retry-After"] != "1" {
		t.Fatal("busy contract lost")
	}
}
func TestMultipartAndRepeatedQuery(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Join(r.URL.Query()["kind"], ",") != "work,release" {
			t.Error("array query lost")
		}
		if e := r.ParseMultipartForm(1024); e != nil {
			t.Fatal(e)
		}
		file, _, e := r.FormFile("file")
		if e != nil {
			t.Fatal(e)
		}
		defer file.Close()
		b, _ := io.ReadAll(file)
		if string(b) != "bytes" {
			t.Error("binary lost")
		}
		writeJSON(w, 201, map[string]any{"ok": true})
	}))
	defer up.Close()
	s := New(testConfig(up.URL), nil)
	r := s.callAPI(principalContext(Principal{PAT: "pat"}), APIInput{Method: "POST", Path: "/api/storage/assets", Query: map[string]any{"kind": []any{"work", "release"}}, Multipart: []Part{{Name: "file", Filename: "test.bin", Base64: base64.StdEncoding.EncodeToString([]byte("bytes"))}}})
	if r.IsError {
		t.Fatal(r)
	}
}
func TestOriginAndDiscovery(t *testing.T) {
	s := New(testConfig("https://site.test"), nil)
	h := s.Handler()
	for _, method := range []string{"POST", "DELETE", "PATCH"} {
		r := httptest.NewRequest(method, "https://site.test/mcp/manage/api/approve", strings.NewReader("{}"))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Errorf("CSRF accepted %s: %d", method, w.Code)
		}
	}
	r := httptest.NewRequest("GET", "https://site.test/.well-known/oauth-protected-resource/mcp", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var v map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if v["resource"] != "https://site.test/mcp" {
		t.Fatal("wrong resource")
	}
	r = httptest.NewRequest("POST", "https://site.test/mcp", strings.NewReader("{}"))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatal("OAuth discovery challenge missing")
	}
}
func TestMCPToolsThroughOfficialClient(t *testing.T) {
	s := New(testConfig("http://localhost"), nil)
	a, b := mcp.NewInMemoryTransports()
	ss, e := s.MCP.Connect(context.Background(), a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, e := client.Connect(context.Background(), b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	list, e := cs.ListTools(context.Background(), nil)
	if e != nil {
		t.Fatalf("tool discovery: %v %v", list, e)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		if names[tool.Name] {
			t.Fatalf("duplicate tool %s", tool.Name)
		}
		names[tool.Name] = true
		if tool.Name == "metafusion_lifecycle_impact" && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
			t.Fatal("impact preview must be read-only")
		}
	}
	if !names["metafusion_lifecycle_impact"] {
		t.Error("missing lifecycle impact preview")
	}
	for _, name := range []string{"metafusion_workspace_create", "metafusion_workspace_list", "metafusion_workspace_get", "metafusion_workspace_edit", "metafusion_workspace_checkout", "metafusion_workspace_stage", "metafusion_workspace_members", "metafusion_workspace_commit", "metafusion_workspace_commits", "metafusion_workspace_push", "metafusion_workspace_rebase", "metafusion_pull_request_create", "metafusion_pull_request_list", "metafusion_pull_request_get", "metafusion_pull_request_edit", "metafusion_pull_request_merge", "metafusion_commit_get", "metafusion_api_call", "catalog_graph_read"} {
		if !names[name] {
			t.Errorf("missing tool %s", name)
		}
	}
	for _, name := range []string{"metafusion_commit_prepare", "metafusion_commit", "metafusion_commit_push", "metafusion_commit_preview", "metafusion_checkout", "catalog_commit_diff"} {
		if names[name] {
			t.Errorf("obsolete tool still exposed: %s", name)
		}
	}
	r, e := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "metafusion://workflow"})
	if e != nil || !strings.Contains(r.Contents[0].Text, "workspace") || !strings.Contains(r.Contents[0].Text, "Sources and candidate checks are optional") {
		t.Fatal("workflow resource missing")
	}
}
func TestRedirectAndPKCEValidation(t *testing.T) {
	for _, r := range []string{"javascript:alert(1)", "http://evil.test/cb", "https://user:pass@site.test/cb", "https://site.test/cb#fragment", "//evil.test/cb"} {
		if validRedirect(r) {
			t.Errorf("unsafe redirect accepted %s", r)
		}
	}
	for _, r := range []string{"https://agent.test/cb", "http://127.0.0.1:1234/cb", "http://localhost/cb"} {
		if !validRedirect(r) {
			t.Errorf("safe redirect rejected %s", r)
		}
	}
}

func TestDCRRateLimitCannotBeBypassedWithUnverifiedHeaders(t *testing.T) {
	s := New(testConfig("https://site.test"), &Store{})
	h := s.Handler()
	for i := 0; i <= 180; i++ {
		r := httptest.NewRequest(http.MethodPost, "https://site.test/mcp/oauth/register", strings.NewReader(`{}`))
		r.RemoteAddr = "198.51.100.10:1234"
		r.Header.Set("Authorization", fmt.Sprintf("Bearer unverified-%d", i))
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		want := http.StatusBadRequest
		if i == 180 {
			want = http.StatusTooManyRequests
		}
		if w.Code != want {
			t.Fatalf("registration request %d: %d %s, want %d", i+1, w.Code, w.Body.String(), want)
		}
	}
}

func TestMCPLandingPage(t *testing.T) {
	s := New(testConfig("https://site.test"), &Store{})
	h := s.Handler()
	req := httptest.NewRequest("GET", "https://site.test/mcp", nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "https://site.test/developer?tab=mcp" {
		t.Fatalf("landing status=%d type=%q body=%q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	api := httptest.NewRequest("GET", "https://site.test/mcp", nil)
	api.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, api)
	if w.Code != 401 || !strings.Contains(w.Body.String(), "no bearer token") {
		t.Fatalf("api without bearer status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestProxyPublicOriginAssets(t *testing.T) {
	// PublicURL is the internal gateway; browser hits a public hostname through the proxy.
	s := New(testConfig("http://127.0.0.1:10100"), &Store{})
	h := s.Handler()
	req := httptest.NewRequest("GET", "http://mf-test.example/mcp/assets/app.js", nil)
	req.Host = "mf-test.example"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Origin", "https://mf-test.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("asset with proxy Origin status=%d type=%q body=%q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	for _, tc := range []struct {
		name, wantType string
	}{
		{"theme-boot.js", "javascript"},
		{"theme.css", "text/css"},
		{"catalog.svg", "image/svg+xml"},
		{"instrument-serif-latin-400-normal.woff2", "font/woff2"},
	} {
		ar := httptest.NewRequest("GET", "http://mf-test.example/mcp/assets/"+tc.name, nil)
		ar.Host = "mf-test.example"
		ar.Header.Set("X-Forwarded-Proto", "https")
		aw := httptest.NewRecorder()
		h.ServeHTTP(aw, ar)
		if aw.Code != 200 || !strings.Contains(aw.Header().Get("Content-Type"), tc.wantType) {
			t.Fatalf("asset %s status=%d type=%q", tc.name, aw.Code, aw.Header().Get("Content-Type"))
		}
	}
	evil := httptest.NewRequest("GET", "http://mf-test.example/mcp/assets/app.js", nil)
	evil.Host = "mf-test.example"
	evil.Header.Set("X-Forwarded-Proto", "https")
	evil.Header.Set("Origin", "https://evil.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, evil)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "origin_not_allowed") {
		t.Fatalf("evil Origin status=%d body=%q", w.Code, w.Body.String())
	}
	// Manage mutating API must accept the proxy public Origin, not only MCP_PUBLIC_URL.
	post := httptest.NewRequest("POST", "http://mf-test.example/mcp/manage/api/approve", strings.NewReader("{}"))
	post.Host = "mf-test.example"
	post.Header.Set("X-Forwarded-Proto", "https")
	post.Header.Set("Origin", "https://mf-test.example")
	post.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, post)
	if w.Code == 403 && strings.Contains(w.Body.String(), "same_origin_required") {
		t.Fatalf("proxy Origin rejected as same_origin_required: %q", w.Body.String())
	}
	if w.Code == 403 && strings.Contains(w.Body.String(), "origin_not_allowed") {
		t.Fatalf("proxy Origin rejected as origin_not_allowed: %q", w.Body.String())
	}
}
func TestFilterSupportedScopesDropsUnsupported(t *testing.T) {
	got := filterSupportedScopes([]string{"mcp.read", "catalog.import.submit", "catalog.entity.edit", "not.a.scope"})
	want := []string{"mcp.read", "catalog.entity.edit"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if slices.Contains(supportedScopes, "catalog.import.submit") {
		t.Fatal("catalog.import.submit must not remain in supportedScopes")
	}
}

func TestBearerExpirationUsesAccessTTL(t *testing.T) {
	// TokenInfo.Expiration must follow short access TTL, never grant.expires_at.
	// Zero Expiration makes go-sdk RequireBearerToken return 401 "token missing expiration".
	accessExp := time.Now().UTC().Add(15 * time.Minute)
	grantExp := time.Now().UTC().Add(30 * 24 * time.Hour)
	cases := []struct {
		name    string
		g       Grant
		wantOK  bool
		wantExp time.Time
	}{
		{"access set, grant nil", Grant{AccessExpires: accessExp}, true, accessExp},
		{"access set, grant also set — still access", Grant{AccessExpires: accessExp, Expires: &grantExp}, true, accessExp},
		{"access zero, grant set — reject (do not fall back)", Grant{Expires: &grantExp}, false, time.Time{}},
		{"both zero — reject", Grant{}, false, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp, ok := bearerExpiration(tc.g)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v", ok, tc.wantOK)
			}
			if ok && !exp.Equal(tc.wantExp) {
				t.Fatalf("exp %v want %v", exp, tc.wantExp)
			}
		})
	}
}
