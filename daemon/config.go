package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Config holds every setting. It never holds secrets: the voxl password is in the login Keychain.
type Config struct {
	Port          int      `json:"port"`
	FileTransfers string   `json:"file_transfers"` // none, upload, download or "upload,download"
	FilesRoot     string   `json:"files_root"`     // empty = voxl's default (home)
	ExtraHosts    []string `json:"extra_hosts"`
	ReadOnly      bool     `json:"read_only"`
	Display       string   `json:"display"` // empty = main display
	Audio         bool     `json:"audio"`
	Clipboard     string   `json:"clipboard"` // true, in, out or false
	ExtraFlags    []string `json:"extra_flags"`

	StartAtLogin    bool `json:"start_at_login"`
	RestartOnCrash  bool `json:"restart_on_crash"`
	AutoStopMinutes int  `json:"auto_stop_minutes"` // 0 = never
	WebStartBlocked bool `json:"web_start_blocked"` // "Stop for good"

	Auth string `json:"auth"` // tailscale, tailscale+password or password

	Publish       bool     `json:"publish"`
	Hostname      string   `json:"hostname"`
	AllowedLogins []string `json:"allowed_logins"` // besides the node's own user; may view and control
}

// How a caller on the tailnet signs in. With tailscale alone, voxl's own login stays on with a random
// secret that only this service knows: voxl's port can be reached without passing this service (other
// userspace nodes on this Mac forward to loopback, with any Host header).
const (
	authTailscale = "tailscale"
	authBoth      = "tailscale+password"
	authPassword  = "password"
)

// secretSource says where voxl-start takes voxl's password from.
func (c Config) secretSource() string {
	if c.Auth == authTailscale {
		return "session"
	}
	return "keychain"
}

func defaultConfig() Config {
	return Config{
		Port: 6901, FileTransfers: "none", Audio: true, Clipboard: "true",
		ExtraHosts: []string{}, ExtraFlags: []string{}, AllowedLogins: []string{},
		StartAtLogin: true, RestartOnCrash: true, Publish: true, Hostname: defaultHostname(), Auth: authTailscale,
	}
}

// defaultHostname is "voxl-" plus this Mac's short name, e.g. voxl-m1b.
func defaultHostname() string {
	name, _ := os.Hostname()
	name, _, _ = strings.Cut(strings.ToLower(name), ".")
	name = strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(name, "-"), "-")
	if name == "" {
		return "voxl"
	}
	if h := "voxl-" + name; len(h) <= 63 {
		return strings.TrimRight(h, "-")
	}
	return strings.TrimRight(("voxl-" + name)[:63], "-")
}

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	dnsName   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	loginName = regexp.MustCompile(`^[^\s@,]+@[^\s@,]+$`)
	flagShape = regexp.MustCompile(`^--([a-z][a-z0-9_-]*)(=[^\x00-\x1f]*)?$`)
)

// protectedFlags are set from other settings, or would weaken voxl's login or network exposure.
var protectedFlags = []string{
	"addr", "port", "allowed-hosts", "allowed-origins", "enable-basic-auth", "basic-auth-password",
	"basic-auth-user", "tls", "tls-cert", "tls-key", "file-transfers", "files-root", "upload-dir",
	"read-only", "display", "audio-enabled", "enable-clipboard",
}

func (c *Config) normalize() {
	trim := func(in []string, lower bool) []string {
		out := []string{}
		for _, s := range in {
			s = strings.TrimSpace(s)
			if lower {
				s = strings.ToLower(s)
			}
			if s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return out
	}
	c.ExtraHosts = trim(c.ExtraHosts, true)
	c.AllowedLogins = trim(c.AllowedLogins, true)
	c.ExtraFlags = trim(c.ExtraFlags, false)
	c.Hostname = strings.ToLower(strings.TrimSpace(c.Hostname))
	c.FilesRoot = strings.TrimSpace(c.FilesRoot)
	c.Display = strings.TrimSpace(c.Display)
}

func (c Config) validate() error {
	if c.Port < 1024 || c.Port > 65535 {
		return errors.New("port must be between 1024 and 65535")
	}
	if !slices.Contains([]string{"none", "upload", "download", "upload,download"}, c.FileTransfers) {
		return errors.New("file transfer must be none, upload, download or upload,download")
	}
	if !slices.Contains([]string{"true", "in", "out", "false"}, c.Clipboard) {
		return errors.New("clipboard must be true, in, out or false")
	}
	if strings.ContainsFunc(c.FilesRoot, unicode.IsControl) {
		return errors.New("the file transfer folder has a control character")
	}
	if c.FilesRoot != "" {
		if st, err := os.Stat(c.FilesRoot); !filepath.IsAbs(c.FilesRoot) || err != nil || !st.IsDir() {
			return errors.New("the file transfer folder must be an existing folder with a full path")
		}
	}
	for _, r := range c.Display {
		if r < '0' || r > '9' {
			return errors.New("display must be a number, or empty for the main display")
		}
	}
	for _, h := range c.ExtraHosts {
		if len(h) > 253 || !dnsName.MatchString(h) {
			return fmt.Errorf("%q is not a plain host name", h)
		}
	}
	for _, l := range c.AllowedLogins {
		if !loginName.MatchString(l) {
			return fmt.Errorf("%q is not a Tailscale login", l)
		}
	}
	for _, f := range c.ExtraFlags {
		m := flagShape.FindStringSubmatch(f)
		if m == nil {
			return fmt.Errorf("extra flag %q must look like --name or --name=value", f)
		}
		// voxl treats _ as - in flag names.
		if slices.Contains(protectedFlags, strings.ReplaceAll(m[1], "_", "-")) {
			return fmt.Errorf("--%s is controlled by another setting", m[1])
		}
	}
	if !slices.Contains([]string{authTailscale, authBoth, authPassword}, c.Auth) {
		return errors.New("sign-in must be tailscale, tailscale+password or password")
	}
	if c.AutoStopMinutes < 0 || c.AutoStopMinutes > 1440 {
		return errors.New("auto-stop must be between 0 and 1440 minutes")
	}
	if !hostLabel.MatchString(c.Hostname) {
		return errors.New("host name may only use a-z, 0-9 and -, up to 63 characters")
	}
	return nil
}

// voxlArgs builds voxl's command line. Extra flags come first: voxl lets the last one win.
func (c Config) voxlArgs(nodeName string) []string {
	hosts := slices.Clone(c.ExtraHosts)
	if n := strings.TrimSuffix(strings.ToLower(nodeName), "."); n != "" && !slices.Contains(hosts, n) {
		hosts = append([]string{n}, hosts...)
	}
	a := slices.Clone(c.ExtraFlags)
	a = append(a, "--addr=127.0.0.1", fmt.Sprintf("--port=%d", c.Port), "--file-transfers="+c.FileTransfers)
	if len(hosts) > 0 {
		a = append(a, "--allowed-hosts="+strings.Join(hosts, ","))
	}
	if c.FilesRoot != "" && c.FileTransfers != "none" {
		a = append(a, "--files-root="+c.FilesRoot)
	}
	if c.ReadOnly {
		a = append(a, "--read-only=true")
	}
	if c.Display != "" {
		a = append(a, "--display="+c.Display)
	}
	if !c.Audio {
		a = append(a, "--audio-enabled=false")
	}
	if c.Clipboard != "true" {
		a = append(a, "--enable-clipboard="+c.Clipboard)
	}
	return a
}

func (c Config) target() *url.URL {
	return &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", c.Port)}
}

// paths are all the files used; tests point them at a temporary directory.
type paths struct{ home string }

func (p paths) dir() string         { return filepath.Join(p.home, "Library/Application Support/voxl-control") }
func (p paths) config() string      { return filepath.Join(p.dir(), "config.json") }
func (p paths) good() string        { return filepath.Join(p.dir(), "config.last-good.json") }
func (p paths) runtime() string     { return filepath.Join(p.dir(), "runtime.json") }
func (p paths) args() string        { return filepath.Join(p.dir(), "voxl-args") }
func (p paths) runningArgs() string { return filepath.Join(p.dir(), "running-args") }
func (p paths) auth() string        { return filepath.Join(p.dir(), "voxl-auth") }
func (p paths) runningAuth() string { return filepath.Join(p.dir(), "running-auth") }
func (p paths) secret() string      { return filepath.Join(p.dir(), "session-secret") }
func (p paths) start() string       { return filepath.Join(p.home, ".local/libexec/voxl-start") }
func (p paths) sock() string        { return filepath.Join(p.dir(), "control.sock") }
func (p paths) tsDir() string       { return filepath.Join(p.home, "Library/Application Support/voxl-tsnet") }
func (p paths) voxlLog() string     { return filepath.Join(p.home, "Library/Logs/voxl.log") }
func (p paths) plist() string {
	return filepath.Join(p.home, "Library/LaunchAgents", voxlLabel+".plist")
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(b, '\n'), 0o600)
}

// loadConfig returns the saved config, or the defaults when there is none yet. A broken file is an
// error, never silently replaced.
func loadConfig(path string) (Config, error) {
	c := defaultConfig()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	c.normalize()
	return c, c.validate()
}

type runtimeState struct {
	NodeName string `json:"node_name"` // the node's real DNS name, as Tailscale gave it
}

func loadRuntime(p paths) (r runtimeState) {
	if b, err := os.ReadFile(p.runtime()); err == nil {
		_ = json.Unmarshal(b, &r)
	}
	return r
}
