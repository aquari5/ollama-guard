// ollama-guard puts API keys, quotas, usage stats and Prometheus metrics in
// front of an Ollama server. One binary, one SQLite file.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
)

var version = "0.1.0-dev"

const usageText = `ollama-guard: API keys, quotas and usage stats in front of Ollama.

Usage:
  ollama-guard serve   [--listen :11435] [--upstream http://127.0.0.1:11434] [--admin-password PASS]
  ollama-guard keys create NAME [--rpd N] [--tpd N] [--rpm N] [--models "llama3*,qwen2.5:7b"] [--admin]
  ollama-guard keys list
  ollama-guard keys revoke NAME
  ollama-guard doctor  [--upstream http://127.0.0.1:11434]
  ollama-guard version

Limits: --rpd requests per day, --tpd tokens per day, --rpm requests per minute (0 = unlimited).
Days reset at 00:00 UTC. Admin keys may pull, push, create, copy and delete models.

Every command takes --db PATH (default: $OLLAMA_GUARD_DB, else <user config dir>/ollama-guard/guard.db).
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("ollama-guard: ")
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "keys":
		err = cmdKeys(os.Args[2:])
	case "doctor":
		var code int
		code, err = cmdDoctor(os.Args[2:], os.Stdout)
		if err == nil && code != 0 {
			os.Exit(code)
		}
	case "version", "--version", "-v":
		fmt.Println("ollama-guard", version)
	case "help", "--help", "-h":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usageText)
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

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", envOr("OLLAMA_GUARD_LISTEN", ":11435"), "address to listen on")
	upstream := fs.String("upstream", envOr("OLLAMA_GUARD_UPSTREAM", "http://127.0.0.1:11434"), "Ollama base URL")
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	adminPw := fs.String("admin-password", os.Getenv("OLLAMA_GUARD_ADMIN_PASSWORD"), "password for the /guard dashboard and /metrics (user: admin)")
	fs.Parse(args)

	st, err := openDB(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	g, err := NewGuard(st, *upstream, *adminPw)
	if err != nil {
		return err
	}
	if n, err := st.CountActiveKeys(); err == nil && n == 0 {
		log.Printf("no API keys yet, so every request gets 401. Create one:  ollama-guard keys create my-laptop")
	}
	if *adminPw == "" {
		log.Printf("dashboard and /metrics are off: set --admin-password or OLLAMA_GUARD_ADMIN_PASSWORD")
	} else {
		log.Printf("dashboard: http://localhost%s/guard (user: admin)", portOf(*listen))
	}
	log.Printf("listening on %s, forwarding to %s (database %s)", *listen, *upstream, *dbPath)
	srv := &http.Server{Addr: *listen, Handler: g, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i:]
	}
	return ""
}

func cmdKeys(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ollama-guard keys create|list|revoke ...")
	}
	sub, rest := args[0], args[1:]
	name, rest := splitName(rest)
	fs := flag.NewFlagSet("keys "+sub, flag.ExitOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	rpd := fs.Int64("rpd", 0, "requests per day (0 = unlimited)")
	tpd := fs.Int64("tpd", 0, "tokens per day (0 = unlimited)")
	rpm := fs.Int64("rpm", 0, "requests per minute (0 = unlimited)")
	models := fs.String("models", "", `comma-separated model patterns this key may use, e.g. "llama3*,qwen2.5:7b" (default: all)`)
	admin := fs.Bool("admin", false, "allow pulling, pushing, creating, copying and deleting models")
	fs.Parse(rest)
	if name == "" {
		name = fs.Arg(0)
	}

	st, err := openDB(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	switch sub {
	case "create":
		if name == "" {
			return errors.New("usage: ollama-guard keys create NAME [--rpd N] [--tpd N] [--rpm N] [--models ...] [--admin]")
		}
		var ms []string
		for _, m := range strings.Split(*models, ",") {
			if m = strings.TrimSpace(m); m != "" {
				ms = append(ms, m)
			}
		}
		token, err := st.CreateKey(Key{Name: name, RPD: *rpd, TPD: *tpd, RPM: *rpm, Models: ms, Admin: *admin})
		if err != nil {
			return err
		}
		fmt.Printf("Created key %q. Copy it now, it is not shown again:\n\n  %s\n\n", name, token)
		fmt.Println("Use it like this:")
		fmt.Printf("  curl http://localhost:11435/api/tags -H 'Authorization: Bearer %s'\n", token)
		fmt.Printf("  OpenAI SDK: base_url=\"http://<host>:11435/v1\", api_key=\"%s\"\n", token)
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
		fmt.Fprintln(tw, "NAME\tKEY\tREQUESTS TODAY\tTOKENS TODAY\tPER MIN\tMODELS\tFLAGS")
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
			}
			ms := "all"
			if len(k.Models) > 0 {
				ms = strings.Join(k.Models, ",")
			}
			fmt.Fprintf(tw, "%s\t%s…\t%s/%s\t%s/%s\t%s\t%s\t%s\n", k.Name, k.Prefix,
				fmtInt(reqs), limitStr(k.RPD), fmtInt(toks), limitStr(k.TPD), limitStr(k.RPM), ms, strings.Join(flags, ","))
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
		return fmt.Errorf("unknown keys command %q (want create, list or revoke)", sub)
	}
}

func limitStr(n int64) string {
	if n == 0 {
		return "∞"
	}
	return fmtInt(n)
}
