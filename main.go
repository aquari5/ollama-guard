// ollama-guard puts API keys, quotas, usage stats and Prometheus metrics in
// front of an Ollama server. One binary, one SQLite file.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

var version = "dev" // set at release time with -ldflags "-X main.version=..."

const usageText = `ollama-guard: API keys, quotas and usage stats in front of Ollama.

Start:
  ollama-guard              start the guard (same as "serve"). The first run prints
                            your admin key and dashboard password.

Commands:
  ollama-guard serve   [--listen :11435] [--upstream http://127.0.0.1:11434] [--admin-password PASS]
  ollama-guard keys create NAME [--rpd N] [--tpd N] [--rpm N] [--models "llama3*,qwen2.5:7b"] [--expires 7d] [--admin]
  ollama-guard keys edit NAME [same flags]   change limits; the key itself stays the same
  ollama-guard keys list
  ollama-guard keys revoke NAME
  ollama-guard reset-password   print a new dashboard password
  ollama-guard install-service [serve flags]   run in the background and start with the computer
  ollama-guard uninstall-service
  ollama-guard doctor  [--upstream http://127.0.0.1:11434]
  ollama-guard version

Limits: --rpd requests per day, --tpd tokens per day, --rpm requests per minute (0 = unlimited).
Days reset at 00:00 UTC. Admin keys may also pull, push, create, copy and delete models.

Every command takes --db PATH (default: $OLLAMA_GUARD_DB, else <user config dir>/ollama-guard/guard.db).
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("ollama-guard: ")
	cmd, args := "serve", []string{}
	if len(os.Args) > 1 {
		cmd, args = os.Args[1], os.Args[2:]
		if strings.HasPrefix(cmd, "-") && cmd != "-h" && cmd != "--help" && cmd != "-v" && cmd != "--version" {
			cmd, args = "serve", os.Args[1:] // "ollama-guard --listen :8080" means serve
		}
	}
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "keys":
		err = cmdKeys(args)
	case "reset-password":
		err = cmdResetPassword(args)
	case "install-service":
		err = cmdInstallService(args)
	case "uninstall-service":
		err = cmdUninstallService(args)
	case "doctor":
		var code int
		code, err = cmdDoctor(args, os.Stdout)
		if err == nil && code != 0 {
			os.Exit(code)
		}
	case "version", "--version", "-v":
		fmt.Println("ollama-guard", version)
	case "help", "--help", "-h":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func defaultDBPath() string {
	if p := os.Getenv("OLLAMA_GUARD_DB"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "ollama-guard.db"
	}
	return filepath.Join(dir, "ollama-guard", "guard.db")
}

func openDB(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return OpenStore(path)
}

// splitName lets the NAME argument come before or after the flags.
func splitName(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

const settingAdminHash = "admin_password_sha256"

// firstRun holds secrets created on this start, to be shown once.
type firstRun struct{ AdminKey, Password string }

// bootstrap makes a fresh database usable with no setup: a dashboard
// password (unless one is given) and a first admin key.
func bootstrap(st *Store, flagPassword string) (firstRun, error) {
	var fr firstRun
	if flagPassword == "" {
		h, err := st.Setting(settingAdminHash)
		if err != nil {
			return fr, err
		}
		if h == "" {
			if fr.Password, err = newPassword(); err != nil {
				return fr, err
			}
			if err := st.SetSetting(settingAdminHash, hashToken(fr.Password)); err != nil {
				return fr, err
			}
		}
	}
	n, err := st.TotalKeys()
	if err != nil {
		return fr, err
	}
	if n == 0 {
		if fr.AdminKey, err = st.CreateKey(Key{Name: "admin", Admin: true}); err != nil {
			return fr, err
		}
	}
	return fr, nil
}

// newPassword returns something like "k7pq-2mxr-9tdw" (~59 bits, no look-alike characters).
func newPassword() (string, error) {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	var b strings.Builder
	for i, c := range raw {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return b.String(), nil
}

func printWelcome(w io.Writer, base string, fr firstRun) {
	if fr.AdminKey == "" && fr.Password == "" {
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  ollama-guard is ready. Save these now, they are shown only once:")
	fmt.Fprintln(w)
	if fr.Password != "" {
		fmt.Fprintf(w, "    Dashboard        %s/guard\n", base)
		fmt.Fprintf(w, "    Login            admin / %s\n", fr.Password)
	}
	if fr.AdminKey != "" {
		fmt.Fprintf(w, "    Admin API key    %s\n", fr.AdminKey)
		fmt.Fprintln(w)
		fmt.Fprintf(w, "  Try it:   curl %s/api/tags -H \"Authorization: Bearer %s\"\n", base, fr.AdminKey)
	}
	fmt.Fprintln(w, "  Then give each person or app its own key in the dashboard.")
	fmt.Fprintln(w)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", envOr("OLLAMA_GUARD_LISTEN", ":11435"), "address to listen on")
	upstream := fs.String("upstream", envOr("OLLAMA_GUARD_UPSTREAM", "http://127.0.0.1:11434"), "Ollama base URL")
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	adminPw := fs.String("admin-password", os.Getenv("OLLAMA_GUARD_ADMIN_PASSWORD"), "fixed dashboard password (default: generated on first run)")
	keepDays := fs.Int("keep-days", envInt("OLLAMA_GUARD_KEEP_DAYS", 90), "delete request logs older than this many days (0 = keep forever)")
	domain := fs.String("domain", os.Getenv("OLLAMA_GUARD_DOMAIN"), "serve HTTPS for this domain (comma-separated for several) with automatic Let's Encrypt certificates")
	email := fs.String("email", os.Getenv("OLLAMA_GUARD_EMAIL"), "optional contact email for Let's Encrypt expiry notices")
	certFile := fs.String("tls-cert", "", "serve HTTPS with this certificate file (PEM)")
	keyFile := fs.String("tls-key", "", "private key for --tls-cert (PEM)")
	acmeDir := fs.String("acme-directory", os.Getenv("OLLAMA_GUARD_ACME_DIRECTORY"), "ACME server for --domain instead of Let's Encrypt (e.g. a company CA)")
	acmeCA := fs.String("acme-ca", os.Getenv("OLLAMA_GUARD_ACME_CA"), "PEM file with root certificates to trust for --acme-directory")
	fs.Parse(args)
	listenSet := false
	fs.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
	tlsOpt := tlsOptions{Domains: splitDomains(*domain), Email: *email, CertDir: defaultCertDir(), CertFile: *certFile, KeyFile: *keyFile,
		ACMEDirectory: *acmeDir, ACMECA: *acmeCA}
	if len(tlsOpt.Domains) > 0 && !listenSet && os.Getenv("OLLAMA_GUARD_LISTEN") == "" {
		*listen = ":443"
	}

	st, err := openDB(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	fr, err := bootstrap(st, *adminPw)
	if err != nil {
		return err
	}
	hash := ""
	if *adminPw != "" {
		hash = hashToken(*adminPw)
	}
	g, err := NewGuard(st, *upstream, hash)
	if err != nil {
		return err
	}
	ln, err := openListener(*listen, tlsOpt)
	if err != nil {
		hint := "is ollama-guard already running? choose another port with --listen"
		if strings.HasSuffix(*listen, ":443") || strings.HasSuffix(*listen, ":80") {
			hint = "ports below 1024 need root on Linux, or: sudo setcap cap_net_bind_service=+ep $(which ollama-guard)"
		}
		return fmt.Errorf("cannot listen on %s: %w (%s)", *listen, err, hint)
	}
	base := publicBase(*listen, tlsOpt)
	printWelcome(os.Stdout, base, fr)
	log.Printf("listening on %s, forwarding to %s", *listen, *upstream)
	log.Printf("dashboard: %s/guard   database: %s", base, *dbPath)
	go startupChecks(g.upstream)
	if *keepDays > 0 {
		go pruneLoop(st, *keepDays)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		log.Printf("shutting down (waiting up to 30 s for open requests)")
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	}
}

// pruneLoop keeps the request log from growing forever.
func pruneLoop(st *Store, days int) {
	for {
		if n, err := st.PruneUsage(time.Now().AddDate(0, 0, -days)); err != nil {
			log.Printf("prune usage log: %v", err)
		} else if n > 0 {
			log.Printf("deleted %d request log rows older than %d days", n, days)
		}
		time.Sleep(24 * time.Hour)
	}
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// startupChecks warns about the two mistakes that make the guard useless:
// Ollama not running, or Ollama reachable directly so people can skip the guard.
func startupChecks(upstream *url.URL) {
	c := &http.Client{Timeout: 3 * time.Second}
	if resp, err := c.Get(strings.TrimRight(upstream.String(), "/") + "/api/version"); err != nil {
		log.Printf("Ollama is not answering at %s yet; requests get 502 until it does (start it with: ollama serve)", upstream)
	} else {
		resp.Body.Close()
	}
	if !isLoopbackHost(upstream.Hostname()) {
		return
	}
	port := upstream.Port()
	if port == "" {
		port = "11434"
	}
	for _, e := range probeInterfaces(port) {
		log.Printf("WARNING: Ollama itself also answers on %s (%s), so people there can skip the guard. Set OLLAMA_HOST=127.0.0.1:%s and restart Ollama.",
			net.JoinHostPort(e.IP.String(), port), scopeName(e.Scope), port)
	}
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func scopeName(s string) string {
	switch s {
	case "public":
		return "a PUBLIC address"
	case "vpn":
		return "your VPN"
	}
	return "your local network"
}

func cmdResetPassword(args []string) error {
	fs := flag.NewFlagSet("reset-password", flag.ExitOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	fs.Parse(args)
	st, err := openDB(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	pw, err := newPassword()
	if err != nil {
		return err
	}
	if err := st.SetSetting(settingAdminHash, hashToken(pw)); err != nil {
		return err
	}
	if err := st.DeleteAllSessions(); err != nil {
		return err
	}
	fmt.Printf("New dashboard login: admin / %s\n(takes effect immediately and logs out every browser; a password set with --admin-password still wins)\n", pw)
	return nil
}

func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i:]
	}
	return ""
}

func cmdKeys(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ollama-guard keys create|edit|list|revoke ...")
	}
	sub, rest := args[0], args[1:]
	name, rest := splitName(rest)
	fs := flag.NewFlagSet("keys "+sub, flag.ExitOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	rpdS := fs.String("rpd", "", "requests per day, e.g. 500 (empty = unlimited)")
	tpdS := fs.String("tpd", "", "tokens per day, e.g. 200k (empty = unlimited)")
	rpmS := fs.String("rpm", "", "requests per minute (empty = unlimited)")
	models := fs.String("models", "", `comma-separated model patterns this key may use, e.g. "llama3*,qwen2.5:7b" (empty = all)`)
	admin := fs.Bool("admin", false, "allow pulling, pushing, creating, copying and deleting models")
	expires := fs.String("expires", "", `when the key stops working: 12h, 7d, 2w, 2027-01-31 or "never"`)
	fs.Parse(rest)
	if name == "" {
		name = fs.Arg(0)
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	st, err := openDB(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	// apply copies the flags that were given onto k.
	apply := func(k *Key, onlySet bool) error {
		for _, l := range []struct {
			flag string
			val  string
			dst  *int64
		}{{"rpd", *rpdS, &k.RPD}, {"tpd", *tpdS, &k.TPD}, {"rpm", *rpmS, &k.RPM}} {
			if onlySet && !set[l.flag] {
				continue
			}
			n, err := parseLimit(l.val)
			if err != nil {
				return fmt.Errorf("--%s: %v", l.flag, err)
			}
			*l.dst = n
		}
		if !onlySet || set["models"] {
			k.Models = splitModels(*models)
		}
		if !onlySet || set["admin"] {
			k.Admin = *admin
		}
		if !onlySet || set["expires"] {
			t, err := parseExpiry(*expires, time.Now())
			if err != nil {
				return fmt.Errorf("--expires: %v", err)
			}
			k.ExpiresAt = t
		}
		return nil
	}

	switch sub {
	case "create":
		if name == "" {
			return errors.New("usage: ollama-guard keys create NAME [--rpd N] [--tpd N] [--rpm N] [--models ...] [--expires 7d] [--admin]")
		}
		k := Key{Name: name}
		if err := apply(&k, false); err != nil {
			return err
		}
		token, err := st.CreateKey(k)
		if err != nil {
			return err
		}
		fmt.Printf("Created key %q. Copy it now, it is not shown again:\n\n  %s\n\n", name, token)
		fmt.Println("Use it like this:")
		fmt.Printf("  curl http://localhost:11435/api/tags -H 'Authorization: Bearer %s'\n", token)
		fmt.Printf("  OpenAI SDK: base_url=\"http://<host>:11435/v1\", api_key=\"%s\"\n", token)
		fmt.Printf("  ollama CLI: OLLAMA_HOST=http://<host>:11435/%s ollama list\n", token)
		return nil
	case "edit":
		if name == "" || len(set) == 0 || (len(set) == 1 && set["db"]) {
			return errors.New(`usage: ollama-guard keys edit NAME [--rpd N] [--tpd N] [--rpm N] [--models ...] [--expires 7d|never] [--admin=true|false]
Only the flags you give change; the key itself stays the same, so apps keep working.`)
		}
		k, err := st.KeyByName(name)
		if err != nil {
			return err
		}
		if k == nil {
			return fmt.Errorf("no active key named %q", name)
		}
		if err := apply(k, true); err != nil {
			return err
		}
		if err := st.UpdateKey(*k); err != nil {
			return err
		}
		fmt.Printf("Updated key %q: %s\n", name, describeKey(k))
		return nil
	case "list":
		keys, err := st.ListKeys()
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			fmt.Println("No keys yet. Create one: ollama-guard keys create my-laptop")
			return nil
		}
		start := dayStart(time.Now())
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tKEY\tREQUESTS TODAY\tTOKENS TODAY\tPER MIN\tMODELS\tEXPIRES\tFLAGS")
		for _, k := range keys {
			reqs, toks, err := st.UsageSince(k.ID, start)
			if err != nil {
				return err
			}
			flags := []string{}
			if k.Admin {
				flags = append(flags, "admin")
			}
			if k.Revoked {
				flags = append(flags, "revoked")
			} else if k.Expired(time.Now()) {
				flags = append(flags, "expired")
			}
			ms := "all"
			if len(k.Models) > 0 {
				ms = strings.Join(k.Models, ",")
			}
			exp := "never"
			if !k.ExpiresAt.IsZero() {
				exp = k.ExpiresAt.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(tw, "%s\t%s…\t%s/%s\t%s/%s\t%s\t%s\t%s\t%s\n", k.Name, k.Prefix,
				fmtInt(reqs), limitStr(k.RPD), fmtInt(toks), limitStr(k.TPD), limitStr(k.RPM), ms, exp, strings.Join(flags, ","))
		}
		return tw.Flush()
	case "revoke":
		if name == "" {
			return errors.New("usage: ollama-guard keys revoke NAME")
		}
		if err := st.RevokeKey(name); err != nil {
			return err
		}
		fmt.Printf("Revoked key %q.\n", name)
		return nil
	default:
		return fmt.Errorf("unknown keys command %q (want create, edit, list or revoke)", sub)
	}
}

func splitModels(s string) []string {
	var ms []string
	for _, m := range strings.Split(s, ",") {
		if m = strings.TrimSpace(m); m != "" {
			ms = append(ms, m)
		}
	}
	return ms
}

func describeKey(k *Key) string {
	ms := "all models"
	if len(k.Models) > 0 {
		ms = "models " + strings.Join(k.Models, ",")
	}
	exp := "never expires"
	if !k.ExpiresAt.IsZero() {
		exp = "expires " + k.ExpiresAt.Local().Format("2006-01-02 15:04")
	}
	admin := ""
	if k.Admin {
		admin = ", admin"
	}
	return fmt.Sprintf("%s requests/day, %s tokens/day, %s/min, %s, %s%s",
		limitStr(k.RPD), limitStr(k.TPD), limitStr(k.RPM), ms, exp, admin)
}

func limitStr(n int64) string {
	if n == 0 {
		return "∞"
	}
	return fmtInt(n)
}
