package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeSelfSigned(t *testing.T, dir string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certFile, keyFile = filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return
}

func TestServesHTTPSWithOwnCertificate(t *testing.T) {
	dir := t.TempDir()
	cf, kf := writeSelfSigned(t, dir)
	st, err := OpenStore(filepath.Join(dir, "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g, _ := NewGuard(st, "http://127.0.0.1:1", "")
	ln, err := openListener("127.0.0.1:0", tlsOptions{CertFile: cf, KeyFile: kf})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g}
	go srv.Serve(ln)
	defer srv.Close()
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := c.Get("https://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.TLS == nil {
		t.Fatalf("https healthz: %d tls=%v", resp.StatusCode, resp.TLS != nil)
	}
	if _, err := openListener("127.0.0.1:0", tlsOptions{CertFile: cf}); err == nil {
		t.Fatal("cert without key should fail")
	}
}

func TestPublicBase(t *testing.T) {
	cases := []struct {
		addr string
		o    tlsOptions
		want string
	}{
		{":11435", tlsOptions{}, "http://localhost:11435"},
		{":443", tlsOptions{Domains: []string{"ai.example.com"}}, "https://ai.example.com"},
		{":8443", tlsOptions{Domains: []string{"ai.example.com"}}, "https://ai.example.com:8443"},
		{":11435", tlsOptions{CertFile: "c.pem"}, "https://localhost:11435"},
	}
	for _, c := range cases {
		if got := publicBase(c.addr, c.o); got != c.want {
			t.Errorf("%s %+v: %s", c.addr, c.o, got)
		}
	}
	if d := splitDomains(" AI.example.com, b.example.com ,"); len(d) != 2 || d[0] != "ai.example.com" {
		t.Errorf("splitDomains: %v", d)
	}
}

func TestServiceFiles(t *testing.T) {
	args := []string{"serve", "--db", "/Users/a b/Library/Application Support/ollama-guard/guard.db", "--listen", ":11435"}
	plist := renderPlist("/usr/local/bin/ollama-guard", args, "/tmp/log & more.log")
	for _, want := range []string{"<string>/usr/local/bin/ollama-guard</string>", "Application Support/ollama-guard/guard.db</string>", "log &amp; more.log", "<key>KeepAlive</key>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q", want)
		}
	}
	unit := renderSystemdUnit("/usr/local/bin/ollama-guard", []string{"serve", "--db", "/home/a b/guard.db", "--domain", "x.example.com"}, false)
	if !strings.Contains(unit, `ExecStart=/usr/local/bin/ollama-guard serve --db "/home/a b/guard.db" --domain x.example.com`) ||
		!strings.Contains(unit, "WantedBy=default.target") {
		t.Errorf("unit:\n%s", unit)
	}
	if !strings.Contains(renderSystemdUnit("/x", nil, true), "WantedBy=multi-user.target") {
		t.Error("system unit should target multi-user")
	}
	if systemdQuote(`50%`) != `"50%%"` {
		t.Errorf("percent quoting: %s", systemdQuote(`50%`))
	}
}

func TestChartHelpers(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 950: "950", 5000: "5,000", 10000: "10K", 162193: "162K", 25500: "25.5K", 1500000: "1.5M", 2000000: "2M"} {
		if got := compact(v); got != want {
			t.Errorf("compact(%v) = %s, want %s", v, got, want)
		}
	}
	for v, want := range map[float64]float64{0: 1, 7: 10, 120: 200, 162193: 200000, 450: 500, 1000: 1000} {
		if got := niceCeil(v); got != want {
			t.Errorf("niceCeil(%v) = %v, want %v", v, got, want)
		}
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	days := make([]DayUsage, 14)
	for i := range days {
		days[i].Day = dayStart(now).AddDate(0, 0, i-13)
	}
	days[3].Tokens, days[3].Requests = 500, 2
	c := buildChart(days, now)
	if c.Empty || c.TotalTokens != 500 || len(c.Bars) != 14 || !c.Bars[13].IsToday || c.Bars[3].Path == "" || c.Bars[2].Path != "" || c.Bars[3].ValueLabel != "500" {
		t.Fatalf("chart: %+v", c)
	}
}

func TestDailyUsageFillsGaps(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	st.LogUsage(UsageRow{TS: now.AddDate(0, 0, -2), KeyID: 1, Method: "POST", Path: "/api/chat", PromptTokens: 10, CompletionTokens: 5})
	st.LogUsage(UsageRow{TS: now, KeyID: 1, Method: "POST", Path: "/api/chat", PromptTokens: 1, CompletionTokens: 1})
	st.LogUsage(UsageRow{TS: now.AddDate(0, 0, -30), KeyID: 1, Method: "POST", Path: "/api/chat", PromptTokens: 99})
	d, err := st.DailyUsage(now, 14)
	if err != nil || len(d) != 14 || d[13].Tokens != 2 || d[11].Tokens != 15 || d[12].Requests != 0 {
		t.Fatalf("%v %+v", err, d)
	}
}

func TestDayCountersMatchTheLog(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 10, 23, 59, 0, 0, time.UTC)
	st.LogUsage(UsageRow{TS: now.Add(-time.Hour), KeyID: 7, Method: "GET", Path: "/", PromptTokens: 10})
	c := newDayCounters(st)
	if r, tk, _ := c.Today(7, now); r != 1 || tk != 10 {
		t.Fatalf("loaded from log: %d %d", r, tk)
	}
	if code, _ := c.Reserve(7, now, 2, 0); code != "" {
		t.Fatal("second request of 2 should pass")
	}
	if code, _ := c.Reserve(7, now, 2, 0); code != "daily_requests" {
		t.Fatalf("third request of 2: %q", code)
	}
	c.AddTokens(7, now, 5)
	if r, tk, _ := c.Today(7, now); r != 2 || tk != 15 {
		t.Fatalf("after reserve+tokens: %d %d", r, tk)
	}
	if code, _ := c.Reserve(7, now, 0, 15); code != "daily_tokens" {
		t.Fatalf("token limit: %q", code)
	}
	tomorrow := now.Add(2 * time.Minute)
	if r, tk, _ := c.Today(7, tomorrow); r != 0 || tk != 0 {
		t.Fatalf("new day should start at zero: %d %d", r, tk)
	}
	c.AddTokens(7, now, 100) // a request that began yesterday does not count today
	if _, tk, _ := c.Today(7, tomorrow); tk != 0 {
		t.Fatal("yesterday's tokens counted today")
	}
}

func TestDailyLimitHoldsUnderParallelRequests(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "burst", RPD: 10})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", h.srv.URL+"/api/chat", strings.NewReader(`{"model":"llama3.2"}`))
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 10 {
		t.Fatalf("limit 10, %d requests got through", ok)
	}
}
