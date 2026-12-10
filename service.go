package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const serviceLabel = "io.github.aquari5.ollama-guard"

// serviceFlags are the serve flags a background service may carry. The
// dashboard password is deliberately not one of them: it would sit in a
// plain-text service file. Use reset-password instead.
var serviceFlags = []string{"listen", "upstream", "keep-days", "domain", "email", "tls-cert", "tls-key", "acme-directory", "acme-ca"}

func cmdInstallService(args []string) error {
	fs := flag.NewFlagSet("install-service", flag.ExitOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	dry := fs.Bool("dry-run", false, "print what would be installed, change nothing")
	vals := map[string]*string{}
	for _, f := range serviceFlags {
		vals[f] = fs.String(f, "", "same as for serve")
	}
	fs.String("admin-password", "", "not allowed here")
	fs.Parse(args)
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["admin-password"] {
		return errors.New("--admin-password would be stored in plain text in the service file; leave it out and use 'ollama-guard reset-password' to change the dashboard password")
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	db, err := filepath.Abs(*dbPath)
	if err != nil {
		return err
	}
	serveArgs := []string{"serve", "--db", db}
	for _, f := range serviceFlags {
		if set[f] {
			serveArgs = append(serveArgs, "--"+f, *vals[f])
		}
	}
	listen := *vals["listen"]
	if listen == "" {
		listen = envOr("OLLAMA_GUARD_LISTEN", ":11435")
		if *vals["domain"] != "" {
			listen = ":443"
		}
	}

	var file, content string
	var commands [][]string
	var after string
	switch runtime.GOOS {
	case "darwin":
		if os.Getuid() == 0 {
			return errors.New("on macOS, run install-service as your normal user, without sudo")
		}
		home, _ := os.UserHomeDir()
		file = filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist")
		content = renderPlist(exe, serveArgs, filepath.Join(home, "Library", "Logs", "ollama-guard.log"))
		domain := "gui/" + strconv.Itoa(os.Getuid())
		commands = [][]string{
			{"launchctl", "bootout", domain + "/" + serviceLabel}, // stop an older copy; may fail harmlessly
			{"launchctl", "bootstrap", domain, file},
		}
		after = "Logs: ~/Library/Logs/ollama-guard.log"
	case "linux":
		system := os.Getuid() == 0
		if system {
			file = "/etc/systemd/system/ollama-guard.service"
			commands = [][]string{{"systemctl", "daemon-reload"}, {"systemctl", "enable", "--now", "ollama-guard"}}
			after = "Logs: journalctl -u ollama-guard -f"
		} else {
			cfg, _ := os.UserConfigDir()
			file = filepath.Join(cfg, "systemd", "user", "ollama-guard.service")
			commands = [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "ollama-guard"}}
			after = "Logs: journalctl --user -u ollama-guard -f\n" +
				"On a server, also run 'sudo loginctl enable-linger $USER' so it keeps running after you log out."
		}
		content = renderSystemdUnit(exe, serveArgs, system)
	default:
		return fmt.Errorf("install-service supports macOS and Linux; on %s, run 'ollama-guard serve' with your system's task scheduler", runtime.GOOS)
	}

	if *dry {
		fmt.Printf("Would write %s:\n\n%s\nand run:\n", file, content)
		for _, c := range commands {
			fmt.Println("  " + strings.Join(c, " "))
		}
		return nil
	}

	// Create the admin key and password now, so they show up here and not
	// in a log file.
	st, err := openDB(db)
	if err != nil {
		return err
	}
	fr, err := bootstrap(st, "")
	st.Close()
	if err != nil {
		return err
	}
	if ln, err := net.Listen("tcp", listen); err != nil {
		fmt.Printf("Note: %s is in use right now. If that is ollama-guard running in a terminal, stop it; the service takes over.\n", listen)
	} else {
		ln.Close()
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		return err
	}
	for i, c := range commands {
		out, err := exec.Command(c[0], c[1:]...).CombinedOutput()
		if err != nil && !(runtime.GOOS == "darwin" && i == 0) {
			return fmt.Errorf("%s: %v\n%s", strings.Join(c, " "), err, out)
		}
	}
	printWelcome(os.Stdout, publicBase(listen, tlsOptions{Domains: splitDomains(*vals["domain"]), CertFile: *vals["tls-cert"]}), fr)
	if waitHealthy(listen, *vals["domain"] != "" || *vals["tls-cert"] != "") {
		fmt.Printf("ollama-guard is running in the background and starts with your computer (%s).\n", file)
	} else {
		fmt.Printf("Installed %s, but ollama-guard is not answering yet. Check the logs.\n", file)
	}
	fmt.Println(after)
	fmt.Println("Remove with: ollama-guard uninstall-service")
	return nil
}

func cmdUninstallService(args []string) error {
	switch runtime.GOOS {
	case "darwin":
		home, _ := os.UserHomeDir()
		file := filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist")
		exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+serviceLabel).Run()
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
	case "linux":
		if os.Getuid() == 0 {
			exec.Command("systemctl", "disable", "--now", "ollama-guard").Run()
			os.Remove("/etc/systemd/system/ollama-guard.service")
			exec.Command("systemctl", "daemon-reload").Run()
		} else {
			exec.Command("systemctl", "--user", "disable", "--now", "ollama-guard").Run()
			cfg, _ := os.UserConfigDir()
			os.Remove(filepath.Join(cfg, "systemd", "user", "ollama-guard.service"))
			exec.Command("systemctl", "--user", "daemon-reload").Run()
		}
	default:
		return fmt.Errorf("nothing to uninstall on %s", runtime.GOOS)
	}
	fmt.Println("ollama-guard no longer runs in the background. Your keys and usage data are kept.")
	return nil
}

func waitHealthy(listen string, tls bool) bool {
	scheme := "http"
	if tls {
		return true // certificates may take a moment; nothing useful to check locally
	}
	url := scheme + "://127.0.0.1" + portOf(listen) + "/healthz"
	c := &http.Client{Timeout: time.Second}
	for i := 0; i < 10; i++ {
		if resp, err := c.Get(url); err == nil {
			resp.Body.Close()
			return resp.StatusCode == 200
		}
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

func renderPlist(exe string, args []string, logFile string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + serviceLabel + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range append([]string{exe}, args...) {
		b.WriteString("\t\t<string>" + xmlEscape(a) + "</string>\n")
	}
	b.WriteString(`	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>` + xmlEscape(logFile) + `</string>
	<key>StandardErrorPath</key>
	<string>` + xmlEscape(logFile) + `</string>
</dict>
</plist>
`)
	return b.String()
}

// systemdQuote quotes one ExecStart argument for systemd.
func systemdQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'\\$%;") {
		return s
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", "$$", "%", "%%")
	return `"` + r.Replace(s) + `"`
}

func renderSystemdUnit(exe string, args []string, system bool) string {
	parts := []string{systemdQuote(exe)}
	for _, a := range args {
		parts = append(parts, systemdQuote(a))
	}
	target := "default.target"
	if system {
		target = "multi-user.target"
	}
	return `[Unit]
Description=ollama-guard: API keys and quotas for Ollama
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=` + strings.Join(parts, " ") + `
Restart=on-failure
RestartSec=3

[Install]
WantedBy=` + target + `
`
}
