package server_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CRACKRAMMER/Inkbranch/internal/auth"
	"github.com/CRACKRAMMER/Inkbranch/internal/citadel"
	"github.com/CRACKRAMMER/Inkbranch/internal/community"
	"github.com/CRACKRAMMER/Inkbranch/internal/config"
	"github.com/CRACKRAMMER/Inkbranch/internal/content"
	"github.com/CRACKRAMMER/Inkbranch/internal/distribution"
	"github.com/CRACKRAMMER/Inkbranch/internal/ops"
	"github.com/CRACKRAMMER/Inkbranch/internal/server"
	"github.com/CRACKRAMMER/Inkbranch/internal/state"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/pquerna/otp/totp"
)

func TestWebhookSSRFRedirectAndPrivateDialBlocked(t *testing.T) {
	var internalHits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer internalTarget.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalTarget.URL+"/secret", http.StatusFound)
	}))
	defer redirector.Close()

	cfg := &config.Config{
		SiteURL:       "https://blog.example.com",
		SessionSecret: "webhook-ssrf-test-secret-32-bytes!",
	}
	st := state.NewMemoryStore()
	disp := distribution.NewWebhookDispatcher(cfg, st)
	// Allow loopback only for the initial test server; redirect MUST still be blocked!
	disp.AllowPrivateForTest = true

	rec, err := disp.DeliverWebhook(context.Background(), state.WebhookRecord{
		ID:        uuid.New(),
		Name:      "Redirector",
		TargetURL: redirector.URL,
		Enabled:   true,
	}, "post.published", map[string]string{"slug": "test"}, 1)
	if err != nil {
		t.Fatalf("DeliverWebhook unexpected transport error: %v", err)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("SSRF redirect leaked to internal target (%d hits)", internalHits.Load())
	}
	if rec == nil || rec.StatusCode == nil || *rec.StatusCode != http.StatusFound {
		t.Fatalf("expected recorded HTTP 302 without following redirect, got %+v", rec)
	}
	if !strings.Contains(rec.ErrorMessage, "redirect blocked") {
		t.Fatalf("expected redirect blocked error message, got %q", rec.ErrorMessage)
	}

	// Verify SafeHTTPClient(allowPrivate=false) blocks loopback, CGNAT, and localhost at dial time.
	safeClient := community.NewSafeHTTPClient(2*time.Second, false)
	for _, blocked := range []string{
		internalTarget.URL,
		"http://localhost:8082/internal",
		"http://100.64.0.1/meta",
		"http://169.254.169.254/latest/meta-data/",
	} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, blocked, nil)
		if resp, derr := safeClient.Do(req); derr == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected SafeHTTPClient to block %s", blocked)
		}
	}
}

func TestTrustedRealIPAndBoundedRateLimiter(t *testing.T) {
	h := newV2Harness(t)
	h.cfg.TrustProxy = true
	h.cfg.TrustedIPHeader = "CF-Connecting-IP"

	// 1. From trusted loopback proxy, True-Client-IP must be ignored while CF-Connecting-IP is honored.
	for i := 0; i < 11; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"nobody@example.com","password":"wrongpassword"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("CF-Connecting-IP", "203.0.113.10")
		// Rotating spoofed True-Client-IP must NOT bypass the rate limit!
		req.Header.Set("True-Client-IP", fmt.Sprintf("198.51.100.%d", i+1))
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		if i < 10 && rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d unexpectedly rate limited", i+1)
		}
		if i == 10 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on 11th login attempt despite rotating True-Client-IP, got %d", rec.Code)
		}
	}

	// 2. From untrusted public peer, spoofed CF-Connecting-IP / X-Forwarded-For must be ignored.
	for i := 0; i < 11; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"nobody@example.com","password":"wrongpassword"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.77:55555"
		req.Header.Set("CF-Connecting-IP", fmt.Sprintf("203.0.113.%d", 100+i))
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", 200+i))
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		if i == 10 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on 11th direct public peer attempt despite spoofed proxy headers, got %d", rec.Code)
		}
	}

	// 3. RateLimiter stays strictly bounded under high-cardinality keys.
	rl := auth.NewBoundedRateLimiter(50)
	for i := 0; i < 200; i++ {
		rl.Allow(fmt.Sprintf("k:%d", i), 5, time.Minute)
	}
	if rl.Len() > 50 {
		t.Fatalf("expected RateLimiter len <= 50, got %d", rl.Len())
	}
}

func TestAdminFriendXSSAndPreviousPathDeletionHardening(t *testing.T) {
	h := newV2Harness(t)
	pwBytes, err := os.ReadFile(h.passFile)
	if err != nil {
		t.Fatal(err)
	}
	initPassword := strings.TrimSpace(string(pwBytes))
	cookie, csrf := h.loginAdmin("admin@example.com", initPassword)
	authH := map[string]string{"X-CSRF-Token": csrf}

	// Reject javascript: and data: URLs in admin friend creation.
	badFriend := h.doJSON(http.MethodPost, "/api/v1/admin/friends", map[string]any{
		"name": "Evil XSS",
		"url":  "javascript:alert(1)",
	}, cookie, authH)
	if badFriend.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for javascript: friend URL, got %d %s", badFriend.Code, badFriend.Body.String())
	}

	badAvatar := h.doJSON(http.MethodPost, "/api/v1/admin/friends", map[string]any{
		"name":      "Bad Avatar",
		"url":       "https://example.com",
		"avatarUrl": "data:text/html,<script>alert(1)</script>",
	}, cookie, authH)
	if badAvatar.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for data: avatar URL, got %d %s", badAvatar.Code, badAvatar.Body.String())
	}

	// Create valid friend, then reject PATCH with javascript: URL.
	goodFriend := h.doJSON(http.MethodPost, "/api/v1/admin/friends", map[string]any{
		"name": "Good Site",
		"url":  "https://example.com",
	}, cookie, authH)
	if goodFriend.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid friend, got %d %s", goodFriend.Code, goodFriend.Body.String())
	}
	var created struct {
		Friend struct {
			ID string `json:"id"`
		} `json:"friend"`
	}
	_ = json.Unmarshal(goodFriend.Body.Bytes(), &created)
	badPatch := h.doJSON(http.MethodPatch, "/api/v1/admin/friends/"+created.Friend.ID, map[string]any{
		"url": "javascript:alert(document.cookie)",
	}, cookie, authH)
	if badPatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for javascript: PATCH friend URL, got %d %s", badPatch.Code, badPatch.Body.String())
	}

	// Arbitrary file deletion via previousPath must be rejected and sentinel file preserved.
	lockDir := filepath.Join(h.cfg.ContentDir, ".locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinelFile := filepath.Join(lockDir, "keep.lock")
	if err := os.WriteFile(sentinelFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	badRename := h.doJSON(http.MethodPost, "/api/v1/admin/content", map[string]any{
		"type":         "note",
		"previousPath": ".locks/keep.lock",
		"rawMarkdown":  "---\ntitle: Safe Note\nslug: safe-note\nstatus: published\ndate: 2026-04-01\n---\nBody",
	}, cookie, authH)
	if badRename.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-indexed previousPath, got %d %s", badRename.Code, badRename.Body.String())
	}
	if _, err := os.Stat(sentinelFile); err != nil {
		t.Fatalf("sentinel file under .locks was deleted: %v", err)
	}

	// Direct content.DeleteDocumentFile defense-in-depth rejects hidden/non-.md paths.
	if err := content.DeleteDocumentFile(h.cfg.ContentDir, ".locks/keep.lock"); err == nil {
		t.Fatalf("expected DeleteDocumentFile to reject hidden path")
	}
	if err := content.DeleteDocumentFile(h.cfg.ContentDir, "posts/not-markdown.txt"); err == nil {
		t.Fatalf("expected DeleteDocumentFile to reject non-.md path")
	}
}

func TestCommentIntrospectFailClosed(t *testing.T) {
	h := newCitadelIntegrationHarness(t, config.AuthModeCitadelOnly)

	// Complete reader OAuth login while Citadel is healthy.
	recLogin := h.doRequest(http.MethodGet, "/api/v1/public/auth/login?rd=/posts/published-sentinel", nil, nil, nil)
	loc, _ := recLogin.Result().Location()
	pkceCookie := findCookieNamed(recLogin, auth.SecurePKCECookieName)
	if pkceCookie == nil {
		t.Fatalf("expected %s cookie", auth.SecurePKCECookieName)
	}
	cbURL := "/api/v1/public/auth/callback?code=auth_code_1&state=" + loc.Query().Get("state")
	recCB := h.doRequest(http.MethodGet, cbURL, nil, []*http.Cookie{pkceCookie}, nil)
	readerCookie := findCookieNamed(recCB, auth.HostReaderSessionCookieName)
	if readerCookie == nil {
		t.Fatalf("expected reader cookie")
	}

	// Point Citadel client at a server returning HTTP 500 on /internal/v1/auth/introspect.
	downCitadel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "citadel down", http.StatusInternalServerError)
	}))
	defer downCitadel.Close()

	h.authSvc.SetCitadel(citadel.NewClient(citadel.Config{
		AppID:          h.cfg.CitadelAppID,
		InternalURL:    downCitadel.URL,
		PublicURL:      h.cfg.CitadelPublicURL,
		InternalSecret: h.cfg.CitadelInternalSecret,
		SiteURL:        h.cfg.SiteURL,
		UpstreamURL:    "http://127.0.0.1:3000",
	}, nil))

	// Comment submission MUST fail closed with 503 when Citadel introspect fails!
	recComment := h.doRequest(
		http.MethodPost,
		"/api/v1/comments",
		map[string]any{
			"type":         "post",
			"slug":         "published-sentinel",
			"bodyMarkdown": "Should fail closed when Citadel is down",
		},
		[]*http.Cookie{readerCookie},
		map[string]string{"Origin": "https://blog.crackrammer.com"},
	)
	if recComment.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 fail-closed when Citadel introspect fails, got %d body=%s", recComment.Code, recComment.Body.String())
	}
}

func TestStrictCSPHeadersHSTSPDFSandboxAndSafeHEAD(t *testing.T) {
	srv, uploadsDir := newTestServer(t)
	h := srv.Handler()

	// Create a PDF upload under uploadsDir.
	pdfPath := filepath.Join(uploadsDir, "report.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n%fake"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Public page headers: strict CSP (no unsafe-inline in script-src), HSTS, Permissions-Policy, JSON preload.
	homeRec := doReq(h, http.MethodGet, "/", nil)
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", homeRec.Code)
	}
	csp := homeRec.Header().Get("Content-Security-Policy")
	if csp == "" || !strings.Contains(csp, "object-src 'none'") || !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("missing strict CSP directives: %q", csp)
	}
	for _, part := range strings.Split(csp, ";") {
		p := strings.TrimSpace(part)
		if strings.HasPrefix(p, "script-src ") {
			if strings.Contains(p, "unsafe-inline") || strings.Contains(p, "unsafe-eval") {
				t.Fatalf("script-src must not allow unsafe-inline or unsafe-eval: %q", p)
			}
		}
	}
	if !strings.Contains(homeRec.Header().Get("Strict-Transport-Security"), "max-age=31536000") {
		t.Fatalf("expected HSTS header on HTTPS SiteURL, got %q", homeRec.Header().Get("Strict-Transport-Security"))
	}
	if !strings.Contains(homeRec.Header().Get("Permissions-Policy"), "camera=()") {
		t.Fatalf("expected Permissions-Policy header, got %q", homeRec.Header().Get("Permissions-Policy"))
	}
	body := homeRec.Body.String()
	if !strings.Contains(body, `<script id="inkbranch-preload" type="application/json">`) {
		t.Fatalf("expected JSON preload script block")
	}
	if strings.Contains(body, "window.__INKBRANCH_DATA__") {
		t.Fatalf("legacy inline window.__INKBRANCH_DATA__ script must not be emitted")
	}

	// 2. Studio page uses X-Frame-Options: DENY and frame-ancestors 'none'.
	studioRec := doReq(h, http.MethodGet, "/blog/", nil)
	if studioRec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(studioRec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("expected DENY + frame-ancestors 'none' on /blog/, got XFO=%q CSP=%q", studioRec.Header().Get("X-Frame-Options"), studioRec.Header().Get("Content-Security-Policy"))
	}

	// 3. PDF upload forces attachment + sandbox CSP.
	pdfRec := doReq(h, http.MethodGet, "/uploads/report.pdf", nil)
	if pdfRec.Code != http.StatusOK ||
		!strings.Contains(pdfRec.Header().Get("Content-Disposition"), "attachment") ||
		pdfRec.Header().Get("Content-Security-Policy") != "sandbox" ||
		pdfRec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("PDF must force attachment + sandbox + octet-stream, got code=%d headers=%v", pdfRec.Code, pdfRec.Header())
	}

	// 4. Safe HEAD works on read routes with empty body.
	for _, p := range []string{"/", "/posts/atomic-writes", "/api/health", "/sitemap.xml", "/robots.txt"} {
		rec := doReq(h, http.MethodHead, p, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD %s = %d, want 200", p, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD %s returned non-empty body (%d bytes)", p, rec.Body.Len())
		}
	}

	// 5. Side-effecting GET paths must NOT be rewritten on HEAD.
	for _, sideEffectPath := range []string{
		"/api/v1/newsletter/confirm?token=abc",
		"/api/v1/newsletter/unsubscribe?token=abc",
		"/api/v1/public/auth/login",
		"/api/v1/public/auth/callback?code=x&state=y",
	} {
		rec := doReq(h, http.MethodHead, sideEffectPath, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("HEAD %s expected 405 to protect side-effect GET, got %d", sideEffectPath, rec.Code)
		}
	}
}

func TestLocalAuthParityHardening(t *testing.T) {
	// 1. Password > 128 bytes rejected, excessive Argon2id params rejected.
	longPass := strings.Repeat("A", auth.MaxPasswordBytes+1)
	if _, err := auth.HashPassword(longPass); err == nil {
		t.Fatalf("expected HashPassword to reject password > %d bytes", auth.MaxPasswordBytes)
	}
	if ok, err := auth.VerifyPassword("shortpass", "$argon2id$v=19$m=99999999,t=3,p=4$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"); err == nil || ok {
		t.Fatalf("expected VerifyPassword to reject excessive Argon2id memory parameter")
	}

	h := newV2Harness(t)
	pwBytes, err := os.ReadFile(h.passFile)
	if err != nil {
		t.Fatal(err)
	}
	initPassword := strings.TrimSpace(string(pwBytes))
	cookie, csrf := h.loginAdmin("admin@example.com", initPassword)
	authH := map[string]string{"X-CSRF-Token": csrf}

	// 2. HTTPS login sets __Host-ibr_session cookie and rejects duplicate session cookies.
	if cookie.Name != auth.HostSessionCookieName || !cookie.Secure || cookie.Path != "/" || cookie.Domain != "" {
		t.Fatalf("expected %s host-only secure cookie, got %+v", auth.HostSessionCookieName, cookie)
	}
	dupReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/overview", nil)
	dupReq.AddCookie(cookie)
	dupReq.AddCookie(&http.Cookie{Name: auth.HostSessionCookieName, Value: "forged"})
	dupRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on duplicate __Host-ibr_session cookies, got %d", dupRec.Code)
	}

	// 3. Enable TOTP, verify repeat SetupTOTP returns 409 Conflict.
	setupRec := h.doJSON(http.MethodPost, "/api/v1/admin/security/totp/setup", nil, cookie, authH)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("totp setup failed: %d %s", setupRec.Code, setupRec.Body.String())
	}
	var setupOut struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(setupRec.Body.Bytes(), &setupOut)
	validCode, err := totp.GenerateCode(setupOut.Secret, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	verifyRec := h.doJSON(http.MethodPost, "/api/v1/admin/security/totp/verify", map[string]string{"code": validCode}, cookie, authH)
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("totp verify failed: %d %s", verifyRec.Code, verifyRec.Body.String())
	}
	reSetupRec := h.doJSON(http.MethodPost, "/api/v1/admin/security/totp/setup", nil, cookie, authH)
	if reSetupRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when re-running SetupTOTP while enabled, got %d %s", reSetupRec.Code, reSetupRec.Body.String())
	}

	// 4. MFA brute-force lockout after 5 wrong codes invalidates challenge even for valid 6th code.
	loginRec := h.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email":    "admin@example.com",
		"password": initPassword,
	}, nil, nil)
	var loginOut struct {
		MFARequired bool   `json:"mfaRequired"`
		MFAToken    string `json:"mfaToken"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginOut)
	if !loginOut.MFARequired || loginOut.MFAToken == "" {
		t.Fatalf("expected MFA challenge, got %+v", loginOut)
	}
	for i := 0; i < 5; i++ {
		badMFA := h.doJSON(http.MethodPost, "/api/v1/auth/mfa/verify", map[string]string{
			"mfaToken": loginOut.MFAToken,
			"code":     "000000",
		}, nil, nil)
		if badMFA.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, badMFA.Code)
		}
	}
	// 6th attempt with the REAL valid code must still fail because challenge was deleted on 5th failure!
	sixthMFA := h.doJSON(http.MethodPost, "/api/v1/auth/mfa/verify", map[string]string{
		"mfaToken": loginOut.MFAToken,
		"code":     validCode,
	}, nil, nil)
	if sixthMFA.Code != http.StatusUnauthorized {
		t.Fatalf("expected locked-out MFA challenge to reject valid 6th attempt with 401, got %d", sixthMFA.Code)
	}

	// 5. Passkey BeginPasskeyLogin hides unknown email existence and ignores spoofed Origin header.
	pkBegin := h.doJSON(http.MethodPost, "/api/v1/auth/passkey/login/begin", map[string]string{
		"email": "definitely-unknown-user@example.com",
	}, nil, map[string]string{"Origin": "https://evil-phisher.example"})
	if pkBegin.Code != http.StatusOK {
		t.Fatalf("expected 200 discoverable fallback for unknown email (no enumeration), got %d %s", pkBegin.Code, pkBegin.Body.String())
	}
	if strings.Contains(pkBegin.Body.String(), "evil-phisher.example") {
		t.Fatalf("WebAuthn options must never reflect untrusted Origin header: %s", pkBegin.Body.String())
	}
}

func TestBackupRestoreMaxFilesLimit(t *testing.T) {
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for i := 0; i < 10002; i++ {
		hdr := &tar.Header{
			Name:     fmt.Sprintf("content/posts/p-%d.md", i),
			Mode:     0o644,
			Size:     0,
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = zw.Close()

	cfg := &config.Config{
		ContentDir: t.TempDir(),
		UploadsDir: t.TempDir(),
		BackupsDir: t.TempDir(),
	}
	_, err = ops.RestoreBackup(context.Background(), cfg, state.NewMemoryStore(), nil, bytes.NewReader(buf.Bytes()))
	if err == nil || !strings.Contains(err.Error(), "max restore file limit") {
		t.Fatalf("expected max restore file limit error, got %v", err)
	}
}

func TestNewsletterDynamicToggleAndLiveLoginPolicy(t *testing.T) {
	// 1. Unconfigured mailer disables Newsletter UI flag and returns 503 on subscribe.
	srv, _ := newTestServer(t)
	h := srv.Handler()

	homeAPI := doReq(h, http.MethodGet, "/api/v1/home", nil)
	if homeAPI.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/home = %d", homeAPI.Code)
	}
	var homeBody server.HomeBody
	_ = json.Unmarshal(homeAPI.Body.Bytes(), &homeBody)
	if homeBody.Site.NewsletterEnabled {
		t.Fatalf("expected Site.NewsletterEnabled=false when mailer unconfigured")
	}

	homeHTML := doReq(h, http.MethodGet, "/", nil)
	if !strings.Contains(homeHTML.Body.String(), `"newsletterEnabled":false`) {
		t.Fatalf("expected SSR preload to contain newsletterEnabled:false")
	}

	subReq := httptest.NewRequest(http.MethodPost, "/api/v1/newsletter/subscribe", strings.NewReader(`{"email":"reader@example.com"}`))
	subReq.Header.Set("Content-Type", "application/json")
	subRec := httptest.NewRecorder()
	h.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when mailer unconfigured, got %d %s", subRec.Code, subRec.Body.String())
	}

	// 2. Live login_policy from Citadel RegisterApp is exposed via /api/v1/public/auth/me.
	for _, policy := range []string{"grant_required", "disabled", "open"} {
		mockCit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/internal/v1/apps/register":
				_ = json.NewEncoder(w).Encode(citadel.RegisterResponse{
					AppID:              "inkbranch",
					OAuthClientID:      "cit_app_inkbranch",
					LoginPolicy:        policy,
					RegistrationPolicy: "disabled",
					RegisteredAt:       time.Now().UTC().Format(time.RFC3339),
				})
			case "/api/v1/public/branding":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":               "Citadel",
					"allow_registration": false,
				})
			default:
				http.NotFound(w, r)
			}
		}))

		ch := newCitadelIntegrationHarness(t, config.AuthModeCitadelOnly)
		citClient := citadel.NewClient(citadel.Config{
			AppID:          ch.cfg.CitadelAppID,
			InternalURL:    mockCit.URL,
			PublicURL:      ch.cfg.CitadelPublicURL,
			InternalSecret: ch.cfg.CitadelInternalSecret,
			SiteURL:        ch.cfg.SiteURL,
			UpstreamURL:    "http://127.0.0.1:3000",
		}, nil)
		ch.authSvc.SetCitadel(citClient)
		if _, err := citClient.RegisterApp(context.Background()); err != nil {
			mockCit.Close()
			t.Fatalf("RegisterApp(%s): %v", policy, err)
		}
		recMe := ch.doRequest(http.MethodGet, "/api/v1/public/auth/me", nil, nil, nil)
		mockCit.Close()
		if recMe.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/public/auth/me (%s) = %d", policy, recMe.Code)
		}
		var me map[string]any
		_ = json.Unmarshal(recMe.Body.Bytes(), &me)
		if me["loginPolicy"] != policy {
			t.Fatalf("expected loginPolicy=%q, got %v", policy, me["loginPolicy"])
		}
	}
}
