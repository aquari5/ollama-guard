package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

// tlsOptions configures HTTPS. With Domains set, certificates come from
// Let's Encrypt automatically; with CertFile/KeyFile, your own are used.
type tlsOptions struct {
	Domains           []string
	Email             string
	CertDir           string
	CertFile, KeyFile string
}

func (o tlsOptions) enabled() bool { return len(o.Domains) > 0 || o.CertFile != "" }

func splitDomains(s string) []string {
	var out []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.TrimSpace(strings.ToLower(d)); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func defaultCertDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "ollama-guard-certs"
	}
	return filepath.Join(dir, "ollama-guard", "certs")
}

// openListener opens the main listener, wrapped in TLS when asked. For Let's
// Encrypt it also tries to serve port 80, which answers HTTP challenges and
// redirects browsers to HTTPS; if port 80 is unavailable the TLS-ALPN
// challenge on the main port still works.
func openListener(addr string, o tlsOptions) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	switch {
	case o.CertFile != "" || o.KeyFile != "":
		if o.CertFile == "" || o.KeyFile == "" {
			ln.Close()
			return nil, errors.New("--tls-cert and --tls-key go together")
		}
		cert, err := tls.LoadX509KeyPair(o.CertFile, o.KeyFile)
		if err != nil {
			ln.Close()
			return nil, fmt.Errorf("load TLS certificate: %w", err)
		}
		return tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}), nil
	case len(o.Domains) > 0:
		if err := os.MkdirAll(o.CertDir, 0o700); err != nil {
			ln.Close()
			return nil, err
		}
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(o.Domains...),
			Cache:      autocert.DirCache(o.CertDir),
			Email:      o.Email,
		}
		go func() {
			srv := &http.Server{Addr: ":80", Handler: m.HTTPHandler(nil), ReadHeaderTimeout: 10 * time.Second}
			if err := srv.ListenAndServe(); err != nil {
				log.Printf("port 80 not available (%v); certificates still work through port %s", err, strings.TrimPrefix(portOf(addr), ":"))
			}
		}()
		log.Printf("HTTPS for %s with certificates from Let's Encrypt (by using --domain you accept their terms: https://letsencrypt.org/repository/)", strings.Join(o.Domains, ", "))
		cfg := m.TLSConfig()
		cfg.MinVersion = tls.VersionTLS12
		return tls.NewListener(ln, cfg), nil
	}
	return ln, nil
}

// publicBase is the URL people should use, for the welcome message.
func publicBase(addr string, o tlsOptions) string {
	if len(o.Domains) > 0 {
		base := "https://" + o.Domains[0]
		if p := portOf(addr); p != ":443" && p != "" {
			base += p
		}
		return base
	}
	scheme := "http"
	if o.CertFile != "" {
		scheme = "https"
	}
	return scheme + "://localhost" + portOf(addr)
}
