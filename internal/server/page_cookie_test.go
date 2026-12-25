package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// ?token= entry: valid token → HttpOnly SameSite=Lax cookie (30d, no
// explicit Path so the browser scopes it to the request-URL directory)
// plus a 302 to the same URL without the token; other params survive.
func TestTokenExchangeRedirectAndCookie(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/tenant/?token=sekrit&days=3", nil)
	if err != nil {
		t.Fatal(err)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc != "?days=3" {
		t.Errorf("Location = %q, want query-only relative ?days=3 (token stripped, rest kept)", loc)
	}
	// regression (public 404 incident): behind a stripping proxy the
	// server sees path "/", but the redirect must NEVER be an absolute
	// path — a query-only Location resolves against the browser's
	// current URL, preserving the /tenant/_status/cpa/ prefix.
	if strings.HasPrefix(loc, "/") {
		t.Errorf("Location = %q: absolute paths break behind a prefix proxy", loc)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != authCookieName || cookies[0].Value != "sekrit" {
		t.Fatalf("cookies = %+v, want single gq_auth=sekrit", cookies)
	}
	c := cookies[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie flags: HttpOnly=%v SameSite=%v", c.HttpOnly, c.SameSite)
	}
	if c.MaxAge != int(authCookieMaxAge) {
		t.Errorf("MaxAge = %d, want %d", c.MaxAge, authCookieMaxAge)
	}
	if c.Path != "" || c.Secure {
		t.Errorf("Path=%q Secure=%v: want default-path scoping without Secure (loopback HTTP admin)", c.Path, c.Secure)
	}
}

// Regression for the public 404 incident: entering via a deep path
// (/tenant/_status/cpa/) must redirect to THAT path without the token. A
// query-only Location is relative, so a following client stays on the
// entry path (browsers resolve it against the current URL).
func TestTokenExchangeRedirectKeepsEntryPath(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	entry := srv.URL + "/tenant/_status/cpa/"
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(entry + "?token=sekrit&days=3")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc != "?days=3" || strings.HasPrefix(loc, "/") {
		t.Fatalf("Location = %q, want query-only ?days=3 (absolute paths 404 behind a stripping proxy)", loc)
	}
	// following the redirect from the entry URL stays on the entry path
	follow, err := jarClient(t).Get(entry + "?token=sekrit&days=3")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, follow)
	if follow.StatusCode != 200 || strings.Contains(page, "输入凭证") {
		t.Fatalf("followed redirect = %d (login?), want 200 dashboard", follow.StatusCode)
	}
	if follow.Request.URL.Path != "/tenant/_status/cpa/" || follow.Request.URL.RawQuery != "days=3" {
		t.Errorf("final URL = %s, want entry path with days=3 and no token", follow.Request.URL)
	}
	// no-params entry: Location is "?" (same URL, empty query)
	resp2, err := noRedirect.Get(entry + "?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.Header.Get("Location") != "?" {
		t.Errorf("bare-entry Location = %q, want ?", resp2.Header.Get("Location"))
	}
}

// Cookie-only access renders the dashboard (no ?token=, no Bearer).
func TestCookieAuthPage(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit") // entry: sets cookie, follows redirect
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != 200 || strings.Contains(page, "输入凭证") {
		t.Fatalf("status = %d, page is login", resp.StatusCode)
	}
	// subsequent request: cookie only
	resp2, err := c.Get(srv.URL + "/?days=7")
	if err != nil {
		t.Fatal(err)
	}
	page2 := readAll(t, resp2)
	if resp2.StatusCode != 200 || strings.Contains(page2, "输入凭证") {
		t.Fatalf("cookie-only status = %d, page is login", resp2.StatusCode)
	}
	if strings.Contains(page2, "sekrit") {
		t.Errorf("token leaked into page source")
	}
}

// Cookie auth also covers the JSON query endpoints; a wrong cookie is 401.
func TestCookieAuthUsageAndWrongCookie(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/usage", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: "sekrit"})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("/usage with cookie = %d, want 200", resp.StatusCode)
	}
	req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/usage", nil)
	req2.AddCookie(&http.Cookie{Name: authCookieName, Value: "nope"})
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp2)
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/usage with wrong cookie = %d, want 401", resp2.StatusCode)
	}
	// empty cookie value: must not count as valid
	req3, _ := http.NewRequest(http.MethodGet, srv.URL+"/usage", nil)
	req3.AddCookie(&http.Cookie{Name: authCookieName, Value: ""})
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp3)
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/usage with empty cookie = %d, want 401", resp3.StatusCode)
	}
}

// Bearer stays the API contract; ?token= still works on JSON endpoints.
func TestBearerStillWorks(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("Bearer /usage = %d, want 200", resp.StatusCode)
	}
	resp2, err := http.Get(srv.URL + "/usage?token=" + url.QueryEscape("sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp2)
	if resp2.StatusCode != 200 {
		t.Fatalf("?token= /usage = %d, want 200", resp2.StatusCode)
	}
}

// Logout JS clears the cookie with the same default-path scoping and the
// legacy localStorage key; nothing in the page writes the token back.
func TestLogoutClearsCookie(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	mustContain(t, page, "logout js",
		"document.cookie = 'gq_auth=; Max-Age=0'",
		`localStorage.removeItem('gq_token_' + location.host)`)
	if strings.Contains(page, "localStorage.setItem") {
		t.Errorf("page still writes the token to localStorage")
	}
	// cookie-unsafe tokens keep the legacy direct render (no 302)
}

func TestCookieSafe(t *testing.T) {
	for _, tok := range []string{"sekrit", "hex-0123-XYZ_~", "with space"} {
		if !cookieSafe(tok) {
			t.Errorf("cookieSafe(%q) = false, want true", tok)
		}
	}
	for _, tok := range []string{"a\"b", "a\\b", "a;b", "a,b", "a\nb", "\x7f", "\x1f"} {
		if cookieSafe(tok) {
			t.Errorf("cookieSafe(%q) = true, want false", tok)
		}
	}
}

// Time sanity: the 30d Max-Age matches the constant used in the exchange.
func TestAuthCookieMaxAge30d(t *testing.T) {
	if want := int((30 * 24 * time.Hour) / time.Second); int(authCookieMaxAge) != want {
		t.Errorf("authCookieMaxAge = %d, want %d", authCookieMaxAge, want)
	}
}
