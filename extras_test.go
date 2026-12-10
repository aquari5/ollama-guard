package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
