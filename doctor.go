package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// exposure describes one address where Ollama answers besides localhost.
type exposure struct {
	IP    net.IP
	Scope string // "public", "vpn", "lan"
}

func classifyIP(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1]&0xC0 == 64 {
		return "vpn" // 100.64.0.0/10: carrier-grade NAT, also Tailscale
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return "lan"
	}
	return "public"
}

// looksLikeOllama asks base+"/" and checks for Ollama's greeting.
func looksLikeOllama(base string, timeout time.Duration) bool {
	c := &http.Client{Timeout: timeout}
	resp, err := c.Get(base + "/")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return strings.Contains(string(b), "Ollama")
}

// probeInterfaces tries every non-loopback address of this machine on the
// given port and returns the ones where Ollama answers.
func probeInterfaces(port string) []exposure {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []exposure
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() || (ipn.IP.To4() == nil && ipn.IP.IsLinkLocalUnicast()) {
				continue
			}
			base := "http://" + net.JoinHostPort(ipn.IP.String(), port)
			if looksLikeOllama(base, 800*time.Millisecond) {
				out = append(out, exposure{IP: ipn.IP, Scope: classifyIP(ipn.IP)})
			}
		}
	}
	return out
}

// cmdDoctor checks whether Ollama is reachable from outside this machine.
// Exit code 1 means Ollama answers on a non-loopback address.
func cmdDoctor(args []string, out io.Writer) (int, error) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	upstream := fs.String("upstream", envOr("OLLAMA_GUARD_UPSTREAM", "http://127.0.0.1:11434"), "Ollama base URL")
	fs.Parse(args)
	u, err := url.Parse(*upstream)
	if err != nil || u.Host == "" {
		return 0, fmt.Errorf("invalid --upstream %q", *upstream)
	}
	port := u.Port()
	if port == "" {
		port = "11434"
	}
	base := strings.TrimRight(*upstream, "/")

	fmt.Fprintln(out, "ollama-guard doctor")
	fmt.Fprintln(out)

	c := &http.Client{Timeout: 3 * time.Second}
	if resp, err := c.Get(base + "/api/version"); err != nil {
		fmt.Fprintf(out, "  ?  Ollama is not answering at %s (%v)\n", base, shortErr(err))
	} else {
		var v struct{ Version string }
		json.NewDecoder(resp.Body).Decode(&v)
		resp.Body.Close()
		fmt.Fprintf(out, "  ✓  Ollama %s is running at %s\n", v.Version, base)
	}

	if h := os.Getenv("OLLAMA_HOST"); h != "" {
		if strings.HasPrefix(h, "0.0.0.0") || strings.HasPrefix(h, "[::]") || strings.HasPrefix(h, ":") {
			fmt.Fprintf(out, "  !  OLLAMA_HOST=%s in this shell: Ollama started from here listens on every network interface\n", h)
		}
	}

	code := 0
	exposed := probeInterfaces(port)
	for _, e := range exposed {
		code = 1
		addr := net.JoinHostPort(e.IP.String(), port)
		switch e.Scope {
		case "public":
			fmt.Fprintf(out, "  ✗  PUBLIC address %s answers as Ollama: anyone on the internet can use (and delete) your models, no password needed\n", addr)
		case "vpn":
			fmt.Fprintf(out, "  !  VPN address %s answers as Ollama: everyone on that VPN/tailnet can use it without a key\n", addr)
		default:
			fmt.Fprintf(out, "  !  Local-network address %s answers as Ollama: anyone on your Wi-Fi/LAN can use it without a key\n", addr)
		}
	}
	if len(exposed) == 0 {
		fmt.Fprintf(out, "  ✓  Ollama only answers on localhost (checked every network interface on port %s)\n", port)
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "  Note: this checks this machine only. If your router forwards a port to it, or a reverse")
	fmt.Fprintln(out, "  proxy/tunnel publishes it, test from outside (e.g. a phone on mobile data):")
	fmt.Fprintf(out, "    curl -m 5 http://<your-public-ip>:%s/api/tags    (it should time out)\n", port)

	if code != 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "  Fix:")
		fmt.Fprintf(out, "    1. Make Ollama listen on localhost only: OLLAMA_HOST=127.0.0.1:%s, then restart Ollama\n", port)
		fmt.Fprintln(out, "    2. Put ollama-guard in front:  ollama-guard serve --listen 0.0.0.0:11435")
		fmt.Fprintln(out, "    3. Give each person or app its own key:  ollama-guard keys create alice --rpd 500")
	}
	return code, nil
}

func shortErr(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		return s[i+2:]
	}
	return s
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
