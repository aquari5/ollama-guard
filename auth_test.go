package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

func browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func login(t *testing.T, c *http.Client, h *harness, pass string) (int, string) {
	t.Helper()
	resp, err := c.PostForm(h.srv.URL+"/guard/login", url.Values{"csrf": {h.guard.csrf}, "password": {pass}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestLoginPageFlow(t *testing.T) {
	h := newHarness(t)
	c := browser(t)
	resp, err := c.Get(h.srv.URL + "/guard")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "Log in to the dashboard") {
		t.Fatal("/guard should lead a logged-out browser to the login page")
	}
	if code, page := login(t, c, h, "wrong"); code != 401 || !strings.Contains(page, "Wrong password") {
		t.Fatalf("wrong password: %d", code)
	}
	if code, page := login(t, c, h, "s3cret"); code != 200 || !strings.Contains(page, "New key") {
		t.Fatalf("right password should land on the dashboard: %d", code)
	}
	// The session also opens metrics and JSON.
	resp, _ = c.Get(h.srv.URL + "/guard/api/usage")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("usage JSON with session: %d", resp.StatusCode)
	}
	// Log out.
	resp, err = c.PostForm(h.srv.URL+"/guard/logout", url.Values{"csrf": {h.guard.csrf}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "Log in to the dashboard") {
		t.Fatal("logout should end on the login page")
	}
	resp, _ = c.Get(h.srv.URL + "/guard/api/usage")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}
}

func TestLoginThrottle(t *testing.T) {
	h := newHarness(t)
	c := browser(t)
	for i := 0; i < maxLoginFails; i++ {
		login(t, c, h, "nope")
	}
	if code, _ := login(t, c, h, "s3cret"); code != 429 {
		t.Fatalf("after %d wrong passwords even the right one must wait: %d", maxLoginFails, code)
	}
	req, _ := http.NewRequest("GET", h.srv.URL+"/metrics", nil)
	req.SetBasicAuth("admin", "s3cret")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("basic auth from a locked-out address: %d", resp.StatusCode)
	}
}

func TestPasswordResetEndsSessions(t *testing.T) {
	h := newHarness(t)
	h.guard.adminHash = ""
	h.store.SetSetting(settingAdminHash, hashToken("first"))
	c := browser(t)
	if code, _ := login(t, c, h, "first"); code != 200 {
		t.Fatal("login")
	}
	h.store.SetSetting(settingAdminHash, hashToken("second"))
	h.store.DeleteAllSessions() // what reset-password does
	resp, _ := c.Get(h.srv.URL + "/guard/api/usage")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("old session after reset: %d", resp.StatusCode)
	}
}

func TestLoginNeedsCSRFToken(t *testing.T) {
	h := newHarness(t)
	resp, _ := http.PostForm(h.srv.URL+"/guard/login", url.Values{"password": {"s3cret"}})
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("login without csrf: %d", resp.StatusCode)
	}
}
